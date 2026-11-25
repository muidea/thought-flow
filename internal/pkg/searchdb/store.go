package searchdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"

	"thoughtflow/internal/pkg/markdown"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
)

type Store struct {
	root         string
	db           *sql.DB
	writeMu      sync.Mutex
	ftsMu        sync.Mutex
	ftsChecked   bool
	ftsAvailable bool
	ftsDirty     bool
	ftsErr       error
	vssMu        sync.Mutex
	vssChecked   bool
	vssAvailable bool
	vssErr       error
	hnswIndexes  map[int]bool
}

func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("duckdb path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	store, err := openDuckDBStore(ctx, path)
	if err == nil {
		return store, nil
	}
	if !isRecoverableDuckDBOpenError(err) {
		return nil, err
	}
	if recoverErr := quarantineDuckDBFiles(path); recoverErr != nil {
		return nil, fmt.Errorf("%w; quarantine duckdb index: %v", err, recoverErr)
	}
	store, retryErr := openDuckDBStore(ctx, path)
	if retryErr != nil {
		return nil, retryErr
	}
	return store, nil
}

func openDuckDBStore(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("duckdb", path)
	if err != nil {
		return nil, err
	}
	store := &Store{db: db, ftsDirty: true, hnswIndexes: map[int]bool{}}
	if err := store.Init(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func isRecoverableDuckDBOpenError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, token := range []string{
		"replaying wal",
		".duckdb.wal",
		"database file",
		"dependency error",
		"fts_main_",
		"cannot drop entry",
	} {
		if strings.Contains(message, token) {
			return true
		}
	}
	return false
}

func quarantineDuckDBFiles(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("duckdb path is required")
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	quarantineDir := filepath.Join(dir, "corrupt-"+stamp)
	matches, err := filepath.Glob(filepath.Join(dir, base+"*"))
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return nil
	}
	if err := os.MkdirAll(quarantineDir, 0o755); err != nil {
		return err
	}
	for _, match := range matches {
		info, err := os.Stat(match)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			continue
		}
		dst := filepath.Join(quarantineDir, filepath.Base(match))
		if err := os.Rename(match, dst); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) VectorRuntimeStatus(ctx context.Context) models.SearchVectorRuntimeStatus {
	status := models.SearchVectorRuntimeStatus{Status: "ready", SemanticSource: "none"}
	if s == nil || s.db == nil {
		status.Status = "degraded"
		status.Error = "search index store is not ready"
		return status
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM thought_embeddings`).Scan(&status.EmbeddingRecords); err != nil {
		status.Status = "degraded"
		status.Error = err.Error()
		return status
	}
	tables, err := s.embeddingVectorTables(ctx)
	if err != nil {
		status.Status = "degraded"
		status.Error = err.Error()
		return status
	}
	status.VectorTables = len(tables)
	for _, table := range tables {
		count, err := s.countRows(ctx, table.name)
		if err != nil {
			status.Status = "degraded"
			status.Error = err.Error()
			return status
		}
		status.VectorRows += count
	}
	if len(tables) > 0 {
		status.SemanticSource = "duckdb_array"
		for _, table := range tables {
			if s.ensureHNSWIndex(ctx, table.dimension) {
				status.HNSWAvailable = true
				status.SemanticSource = "duckdb_hnsw"
				break
			}
		}
	} else if status.EmbeddingRecords > 0 {
		status.SemanticSource = "json_cosine"
	}
	return status
}

type embeddingVectorTable struct {
	name      string
	dimension int
}

func (s *Store) embeddingVectorTables(ctx context.Context) ([]embeddingVectorTable, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT table_name
		FROM information_schema.tables
		WHERE table_schema = 'main' AND table_name LIKE 'thought_embedding_vectors_%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := []embeddingVectorTable{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		dimension, ok := embeddingVectorTableDimension(name)
		if !ok {
			continue
		}
		tables = append(tables, embeddingVectorTable{name: name, dimension: dimension})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func embeddingVectorTableDimension(name string) (int, bool) {
	raw := strings.TrimPrefix(name, "thought_embedding_vectors_")
	if raw == name || raw == "" {
		return 0, false
	}
	dimension, err := strconv.Atoi(raw)
	if err != nil || dimension <= 0 {
		return 0, false
	}
	return dimension, true
}

func (s *Store) countRows(ctx context.Context, tableName string) (int, error) {
	if _, ok := embeddingVectorTableDimension(tableName); !ok {
		return 0, errors.New("invalid embedding vector table")
	}
	row := s.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s`, tableName))
	var count int
	if err := row.Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) Init(ctx context.Context) error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS thoughts (
			id VARCHAR PRIMARY KEY,
			path VARCHAR,
			title VARCHAR,
			type VARCHAR,
			url VARCHAR,
			created_at TIMESTAMP,
			updated_at TIMESTAMP,
			content_hash VARCHAR,
			capture_status VARCHAR,
			refine_status VARCHAR,
			index_status VARCHAR,
			topic_status VARCHAR,
			topic_ids VARCHAR,
 indexed_revision_id VARCHAR
		)`,
		`CREATE TABLE IF NOT EXISTS thought_contents (
			thought_id VARCHAR PRIMARY KEY,
			search_text VARCHAR,
			summary VARCHAR,
			tags VARCHAR,
			updated_at TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS thought_embeddings (
			thought_id VARCHAR,
			model VARCHAR,
			dimension INTEGER,
			vector VARCHAR,
			content_hash VARCHAR,
			created_at TIMESTAMP
		)`,
	}
	for _, query := range queries {
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	if err := execIgnoreColumnExists(ctx, s.db, `ALTER TABLE thoughts ADD COLUMN topic_ids VARCHAR`); err != nil {
		return err
	}
	return execIgnoreColumnExists(ctx, s.db, `ALTER TABLE thoughts ADD COLUMN indexed_revision_id VARCHAR`)
}

func execIgnoreColumnExists(ctx context.Context, db *sql.DB, query string) error {
	if _, err := db.ExecContext(ctx, query); err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "already exists") || strings.Contains(message, "duplicate") {
			return nil
		}
		return err
	}
	return nil
}

func execIgnoreIndexExists(ctx context.Context, db *sql.DB, query string) error {
	if _, err := db.ExecContext(ctx, query); err != nil {
		message := strings.ToLower(err.Error())
		if strings.Contains(message, "already exists") || strings.Contains(message, "duplicate") {
			return nil
		}
		return err
	}
	return nil
}

func (s *Store) markFTSDirty() {
	s.ftsMu.Lock()
	s.ftsDirty = true
	s.ftsMu.Unlock()
}

type sqlExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) IndexThought(ctx context.Context, thought models.Thought, content models.ThoughtContent) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.dropMutableHNSWIndexes(ctx); err != nil {
		return err
	}
	tables, err := s.embeddingVectorTables(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := indexThought(ctx, tx, thought, content); err != nil {
		return err
	}
	// Remove vectors for changed normalized metadata in the same transaction.
	hash := models.ContentHash(models.EmbeddingText(thought))
	if _, err = tx.ExecContext(ctx, `DELETE FROM thought_embeddings WHERE thought_id=? AND content_hash<>?`, thought.ID, hash); err != nil {
		return err
	}

	for _, table := range tables {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table.name+` WHERE thought_id=? AND content_hash<>?`, thought.ID, hash); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.markFTSDirty()
	return nil
}

func indexThought(ctx context.Context, exec sqlExecutor, thought models.Thought, content models.ThoughtContent) error {
	if thought.ID == "" {
		return errors.New("thought id is required")
	}
	_, err := exec.ExecContext(ctx, `DELETE FROM thoughts WHERE id = ?`, thought.ID)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `DELETE FROM thought_contents WHERE thought_id = ?`, thought.ID)
	if err != nil {
		return err
	}
	title := thought.DisplayTitle
	if title == "" {
		title = firstNonEmpty(thought.UserTitle, thought.ExtractedTitle, thought.ID)
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO thoughts (
		id, path, title, type, url, created_at, updated_at, content_hash,
		capture_status, refine_status, index_status, topic_status, topic_ids,indexed_revision_id
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		thought.ID, thought.Path, title, thought.Type, thought.URL, thought.CreatedAt, thought.UpdatedAt,
		thought.ContentHash, thought.CaptureStatus, thought.RefineStatus, models.IndexStatusIndexed, thought.TopicStatus,
		strings.Join(thought.TopicIDs, ","), thoughtRevision(thought),
	)
	if err != nil {
		return err
	}
	searchText := buildSearchText(thought, content)
	tags := strings.Join(append(append([]string{}, thought.UserTags...), thought.AITags...), ",")
	_, err = exec.ExecContext(ctx, `INSERT INTO thought_contents (
		thought_id, search_text, summary, tags, updated_at
	) VALUES (?, ?, ?, ?, ?)`, thought.ID, searchText, thought.Summary, tags, time.Now().UTC())
	if err != nil {
		return err
	}

	return nil
}

func (s *Store) DeleteThought(ctx context.Context, thoughtID string) (err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.dropMutableHNSWIndexes(ctx); err != nil {
		return err
	}
	thoughtID = strings.TrimSpace(thoughtID)
	if thoughtID == "" {
		return errors.New("thought id is required")
	}
	tables, err := s.embeddingVectorTables(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for _, statement := range []string{
		`DELETE FROM thought_contents WHERE thought_id = ?`,
		`DELETE FROM thought_embeddings WHERE thought_id = ?`,
		`DELETE FROM thoughts WHERE id = ?`,
	} {
		if _, err = tx.ExecContext(ctx, statement, thoughtID); err != nil {
			return err
		}
	}
	for _, table := range tables {
		if _, err = tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE thought_id = ?`, table.name), thoughtID); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.markFTSDirty()
	return nil
}

func (s *Store) IndexEmbedding(ctx context.Context, record models.EmbeddingRecord) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.dropMutableHNSWIndexes(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := indexEmbedding(ctx, tx, record); err != nil {
		return err
	}
	return tx.Commit()
}

func indexEmbedding(ctx context.Context, exec sqlExecutor, record models.EmbeddingRecord) error {
	if record.ThoughtID == "" {
		return errors.New("thought id is required")
	}
	if len(record.Vector) == 0 {
		return errors.New("embedding vector is required")
	}
	if record.Dimension == 0 {
		record.Dimension = len(record.Vector)
	}
	if record.Dimension != len(record.Vector) {
		return errors.New("embedding dimension does not match vector length")
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(record.Vector)
	if err != nil {
		return err
	}
	if _, err := exec.ExecContext(ctx, `DELETE FROM thought_embeddings WHERE thought_id = ? AND model = ?`, record.ThoughtID, record.Model); err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO thought_embeddings (
		thought_id, model, dimension, vector, content_hash, created_at
	) VALUES (?, ?, ?, ?, ?, ?)`, record.ThoughtID, record.Model, record.Dimension, string(raw), record.ContentHash, record.CreatedAt)
	if err != nil {
		return err
	}
	if err := indexEmbeddingVector(ctx, exec, record); err != nil {
		return err
	}
	return nil
}

// ReadWorkspace completes all fallible file reads before replacing the index.
func ReadWorkspace(rootPath string) ([]models.ThoughtSnapshot, error) {
	ids, e := markdown.ListThoughtIDs(rootPath)
	if e != nil {
		return nil, e
	}
	out := []models.ThoughtSnapshot{}
	for _, id := range ids {
		t, c, e := markdown.ReadThought(rootPath, id)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, e
		}
		out = append(out, models.ThoughtSnapshot{Thought: t, Content: c})
	}
	return out, nil
}

func (s *Store) ReindexWorkspace(ctx context.Context, rootPath string) (int, error) {
	snapshots, err := ReadWorkspace(rootPath)
	if err != nil {
		return 0, err
	}
	embeddings := []models.EmbeddingRecord{}
	for _, snapshot := range snapshots {
		if cached, ok := s.GetEmbedding(ctx, snapshot.Thought.ID, ""); ok && cached.ContentHash == models.ContentHash(models.EmbeddingText(snapshot.Thought)) {
			embeddings = append(embeddings, cached)
		}
	}
	return len(snapshots), s.ReplaceWorkspace(ctx, snapshots, embeddings)
}

// ReplaceWorkspace publishes text and vectors together. A failed build leaves
// the previous complete index usable by readers.
func (s *Store) ReplaceWorkspace(ctx context.Context, snapshots []models.ThoughtSnapshot, embeddings []models.EmbeddingRecord) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.dropMutableHNSWIndexes(ctx); err != nil {
		return err
	}
	tables, err := s.embeddingVectorTables(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range append([]embeddingVectorTable{{name: "thought_contents"}, {name: "thoughts"}, {name: "thought_embeddings"}}, tables...) {
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+table.name); err != nil {
			return err
		}
	}
	for _, snapshot := range snapshots {
		if err = indexThought(ctx, tx, snapshot.Thought, snapshot.Content); err != nil {
			return err
		}
	}
	for _, record := range embeddings {
		if err = indexEmbedding(ctx, tx, record); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.markFTSDirty()
	return nil
}

func (s *Store) UpdateTopicMembers(ctx context.Context, topic models.Topic) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id, topic_ids FROM thoughts`)
	if err != nil {
		return err
	}
	updates := map[string]string{}
	members := map[string]bool{}
	for _, id := range topic.Members {
		members[id] = true
	}
	for rows.Next() {
		var id, raw string
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		ids := []string{}
		found := false
		for _, value := range splitCSV(raw) {
			if value == topic.ID {
				found = true
				if !members[id] {
					continue
				}
			}
			ids = append(ids, value)
		}
		if members[id] && !found {
			ids = append(ids, topic.ID)
		}
		joined := strings.Join(ids, ",")
		if joined != raw {
			updates[id] = joined
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, raw := range updates {
		if _, err = tx.ExecContext(ctx, `UPDATE thoughts SET topic_ids=? WHERE id=?`, raw, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ensureFTSIndex(ctx context.Context) bool {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.ftsMu.Lock()
	defer s.ftsMu.Unlock()

	if !s.ftsChecked {
		s.ftsChecked = true
		if err := s.loadFTS(ctx); err != nil {
			s.ftsAvailable = false
			s.ftsErr = err
			return false
		}
		s.ftsAvailable = true
		s.ftsErr = nil
		s.ftsDirty = true
	}
	if !s.ftsAvailable {
		return false
	}
	if !s.ftsDirty {
		return true
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA create_fts_index('thought_contents', 'thought_id', 'search_text', overwrite = 1)`); err != nil {
		s.ftsAvailable = false
		s.ftsErr = err
		return false
	}
	s.ftsDirty = false
	s.ftsErr = nil
	return true
}

func (s *Store) loadFTS(ctx context.Context) error {
	return withNormalizedProxyEnv(func() error {
		s.configureDuckDBProxy(ctx)
		if _, err := s.db.ExecContext(ctx, `LOAD fts`); err == nil {
			return nil
		}
		if _, err := s.db.ExecContext(ctx, `INSTALL fts`); err != nil {
			return err
		}
		_, err := s.db.ExecContext(ctx, `LOAD fts`)
		return err
	})
}

// The bundled VSS extension can crash when a transaction deletes and reinserts
// vectors covered by a persistent HNSW index. Treat HNSW as a disposable read
// accelerator: drop it before mutations and lazily recreate it after commit.
// Callers hold writeMu, which also serializes index creation.
func (s *Store) dropMutableHNSWIndexes(ctx context.Context) error {
	s.vssMu.Lock()
	defer s.vssMu.Unlock()
	tables, err := s.embeddingVectorTables(ctx)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if _, err := s.db.ExecContext(ctx, `DROP INDEX IF EXISTS `+embeddingHNSWIndexName(table.dimension)); err != nil {
			return err
		}
	}
	s.hnswIndexes = map[int]bool{}
	return nil
}

func (s *Store) ensureHNSWIndex(ctx context.Context, dimension int) bool {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tableName, err := embeddingVectorTableName(dimension)
	if err != nil {
		return false
	}

	s.vssMu.Lock()
	defer s.vssMu.Unlock()

	if !s.vssChecked {
		s.vssChecked = true
		if err := s.loadVSS(ctx); err != nil {
			s.vssAvailable = false
			s.vssErr = err
			return false
		}
		s.vssAvailable = true
		s.vssErr = nil
	}
	if !s.vssAvailable {
		return false
	}
	if s.hnswIndexes == nil {
		s.hnswIndexes = map[int]bool{}
	}
	if s.hnswIndexes[dimension] {
		return true
	}
	indexName := embeddingHNSWIndexName(dimension)
	query := fmt.Sprintf(`CREATE INDEX %s ON %s USING HNSW (vector) WITH (metric = 'cosine')`, indexName, tableName)
	if err := execIgnoreIndexExists(ctx, s.db, query); err != nil {
		s.vssErr = err
		return false
	}
	s.hnswIndexes[dimension] = true
	s.vssErr = nil
	return true
}

func (s *Store) loadVSS(ctx context.Context) error {
	return withNormalizedProxyEnv(func() error {
		s.configureDuckDBProxy(ctx)
		if _, err := s.db.ExecContext(ctx, `LOAD vss`); err == nil {
			_, _ = s.db.ExecContext(ctx, `SET hnsw_enable_experimental_persistence = true`)
			return nil
		}
		if _, err := s.db.ExecContext(ctx, `INSTALL vss`); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `LOAD vss`); err != nil {
			return err
		}
		_, _ = s.db.ExecContext(ctx, `SET hnsw_enable_experimental_persistence = true`)
		return nil
	})
}

func (s *Store) configureDuckDBProxy(ctx context.Context) {
	for _, key := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		value, ok := os.LookupEnv(key)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `SET http_proxy = ?`, strings.TrimSuffix(value, "/")); err == nil {
			return
		}
	}
}

func withNormalizedProxyEnv(run func() error) error {
	keys := []string{
		"http_proxy",
		"https_proxy",
		"ftp_proxy",
		"all_proxy",
		"HTTP_PROXY",
		"HTTPS_PROXY",
		"FTP_PROXY",
		"ALL_PROXY",
	}
	type previousValue struct {
		value string
		ok    bool
	}
	previous := map[string]previousValue{}
	for _, key := range keys {
		value, ok := os.LookupEnv(key)
		previous[key] = previousValue{value: value, ok: ok}
		if ok {
			os.Setenv(key, strings.TrimSuffix(value, "/"))
		}
	}
	defer func() {
		for _, key := range keys {
			value := previous[key]
			if value.ok {
				os.Setenv(key, value.value)
			} else {
				os.Unsetenv(key)
			}
		}
	}()
	return run()
}

func indexEmbeddingVector(ctx context.Context, exec sqlExecutor, record models.EmbeddingRecord) error {
	tableName, err := embeddingVectorTableName(record.Dimension)
	if err != nil {
		return err
	}
	if _, err := exec.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		thought_id VARCHAR,
		model VARCHAR,
		vector FLOAT[%d],
		content_hash VARCHAR,
		created_at TIMESTAMP
	)`, tableName, record.Dimension)); err != nil {
		return err
	}
	if _, err := exec.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE thought_id = ? AND model = ?`, tableName), record.ThoughtID, record.Model); err != nil {
		return err
	}
	args := []any{record.ThoughtID, record.Model}
	for _, value := range record.Vector {
		args = append(args, value)
	}
	args = append(args, record.ContentHash, record.CreatedAt)
	_, err = exec.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (
		thought_id, model, vector, content_hash, created_at
	) VALUES (?, ?, %s, ?, ?)`, tableName, arrayValueExpression(record.Dimension)), args...)
	return err
}

func embeddingVectorTableName(dimension int) (string, error) {
	if dimension <= 0 {
		return "", errors.New("embedding dimension is required")
	}
	if dimension > 8192 {
		return "", errors.New("embedding dimension is too large")
	}
	return fmt.Sprintf("thought_embedding_vectors_%d", dimension), nil
}

func embeddingHNSWIndexName(dimension int) string {
	return fmt.Sprintf("thought_embedding_vectors_%d_hnsw_cosine", dimension)
}

func arrayValueExpression(dimension int) string {
	parts := make([]string, dimension)
	for idx := range parts {
		parts[idx] = "?::FLOAT"
	}
	return fmt.Sprintf("array_value(%s)::FLOAT[%d]", strings.Join(parts, ", "), dimension)
}

func (s *Store) keywordScoresFromFTS(ctx context.Context, query string) (map[string]float64, bool) {
	query = strings.TrimSpace(query)
	if query == "" || !s.ensureFTSIndex(ctx) {
		return nil, false
	}
	rows, err := s.db.QueryContext(ctx, `SELECT thought_id, score
		FROM (
			SELECT thought_id, fts_main_thought_contents.match_bm25(thought_id, ?, conjunctive := 1) AS score
			FROM thought_contents
		) sq
		WHERE score IS NOT NULL`, query)
	if err != nil {
		return nil, false
	}
	defer rows.Close()

	scores := map[string]float64{}
	maxScore := 0.0
	for rows.Next() {
		var thoughtID string
		var rawScore float64
		if err := rows.Scan(&thoughtID, &rawScore); err != nil {
			return nil, false
		}
		scores[thoughtID] = rawScore
		if rawScore > maxScore {
			maxScore = rawScore
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	if maxScore <= 0 {
		return scores, true
	}
	for thoughtID, rawScore := range scores {
		scores[thoughtID] = rawScore / maxScore
	}
	return scores, true
}

func (s *Store) semanticScoresFromDuckDB(ctx context.Context, queryVector []float64, model string, limit int) (map[string]float64, bool, string) {
	dimension := len(queryVector)
	tableName, err := embeddingVectorTableName(dimension)
	if err != nil {
		return nil, false, ""
	}
	if s.ensureHNSWIndex(ctx, dimension) {
		if scores, ok := s.semanticScoresFromHNSW(ctx, tableName, queryVector, model, limit); ok {
			return scores, true, "duckdb_hnsw"
		}
	}
	args := make([]any, 0, dimension+1)
	for _, value := range queryVector {
		args = append(args, value)
	}
	where := "1=1"
	if strings.TrimSpace(model) != "" {
		where = "model = ?"
		args = append(args, model)
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT thought_id, array_cosine_similarity(vector, %s) AS score
		FROM %s
		WHERE %s`, arrayValueExpression(dimension), tableName, where), args...)
	if err != nil {
		return nil, false, ""
	}
	defer rows.Close()

	scores := map[string]float64{}
	for rows.Next() {
		var thoughtID string
		var score float64
		if err := rows.Scan(&thoughtID, &score); err != nil {
			return nil, false, ""
		}
		if score < 0 {
			score = 0
		}
		if existing, ok := scores[thoughtID]; !ok || score > existing {
			scores[thoughtID] = score
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, ""
	}
	return scores, true, "duckdb_array"
}

func (s *Store) semanticScoresFromHNSW(ctx context.Context, tableName string, queryVector []float64, model string, limit int) (map[string]float64, bool) {
	dimension := len(queryVector)
	if limit <= 0 {
		limit = 100
	}
	firstVectorArgs := make([]any, 0, dimension)
	secondVectorArgs := make([]any, 0, dimension)
	for _, value := range queryVector {
		firstVectorArgs = append(firstVectorArgs, value)
		secondVectorArgs = append(secondVectorArgs, value)
	}
	where := "1=1"
	args := []any{}
	args = append(args, firstVectorArgs...)
	if strings.TrimSpace(model) != "" {
		where = "model = ?"
		args = append(args, model)
	}
	args = append(args, secondVectorArgs...)
	args = append(args, limit)
	vectorExpr := arrayValueExpression(dimension)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT thought_id, 1 - distance AS score
		FROM (
			SELECT thought_id, array_cosine_distance(vector, %s) AS distance
			FROM %s
			WHERE %s
			ORDER BY array_cosine_distance(vector, %s)
			LIMIT ?
		) ranked`, vectorExpr, tableName, where, vectorExpr), args...)
	if err != nil {
		s.vssErr = err
		return nil, false
	}
	defer rows.Close()

	scores := map[string]float64{}
	for rows.Next() {
		var thoughtID string
		var score float64
		if err := rows.Scan(&thoughtID, &score); err != nil {
			s.vssErr = err
			return nil, false
		}
		if score < 0 {
			score = 0
		}
		if score > 1 {
			score = 1
		}
		if existing, ok := scores[thoughtID]; !ok || score > existing {
			scores[thoughtID] = score
		}
	}
	if err := rows.Err(); err != nil {
		s.vssErr = err
		return nil, false
	}
	return scores, true
}

func semanticCandidateLimit(page int, pageSize int) int {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	limit := page * pageSize * 4
	if limit < 100 {
		return 100
	}
	if limit > 1000 {
		return 1000
	}
	return limit
}

func searchFilterWhere(query models.SearchQuery) (string, []any) {
	where := "1=1"
	args := []any{}
	if strings.TrimSpace(query.TopicID) != "" {
		where = where + " AND list_contains(string_split(lower(coalesce(t.topic_ids, '')), ','), ?)"
		args = append(args, strings.ToLower(strings.TrimSpace(query.TopicID)))
	}
	if len(query.Tags) > 0 {
		tagClauses := []string{}
		for _, tag := range query.Tags {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				continue
			}
			tagClauses = append(tagClauses, "list_contains(string_split(lower(coalesce(c.tags, '')), ','), ?)")
			args = append(args, strings.ToLower(tag))
		}
		if len(tagClauses) > 0 {
			where = where + " AND (" + strings.Join(tagClauses, " OR ") + ")"
		}
	}
	if !query.From.IsZero() {
		where = where + " AND t.updated_at >= ?"
		args = append(args, query.From)
	}
	if !query.To.IsZero() {
		where = where + " AND t.updated_at <= ?"
		args = append(args, query.To)
	}
	return where, args
}

func (s *Store) SetWorkspaceRoot(root string) { s.root = root }
func (s *Store) Search(ctx context.Context, query models.SearchQuery) (models.SearchResponse, error) {
	var eligible map[string]models.ObjectLocation
	if s.root != "" {
		r := objectlocation.For(s.root)
		var release func()
		ctx, release = r.NamespaceRead(ctx)
		defer release()
		var e error
		eligible, e = r.Eligible(ctx, query.Scope, query.TopicID)
		if e != nil {
			return models.SearchResponse{}, e
		}
	}

	page := query.Page
	if page <= 0 {
		page = 1
	}
	pageSize := query.PageSize
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize
	mode := strings.ToLower(strings.TrimSpace(query.Mode))
	if mode == "" {
		mode = "hybrid"
	}
	sortMode := normalizedSearchSort(query.Sort)
	useVector := len(query.QueryVector) > 0 && (mode == "semantic" || mode == "hybrid")
	trimmedQuery := strings.TrimSpace(query.Query)
	ftsScores, useFTS := s.keywordScoresFromFTS(ctx, trimmedQuery)
	semanticScores, useDuckDBVector, duckDBSemanticSource := map[string]float64{}, false, ""
	if useVector && eligible == nil {
		semanticScores, useDuckDBVector, duckDBSemanticSource = s.semanticScoresFromDuckDB(ctx, query.QueryVector, query.EmbeddingModel, semanticCandidateLimit(page, pageSize))
	}
	keywordSource := "like"
	if useFTS {
		keywordSource = "duckdb_fts"
	}
	semanticSource := "none"
	if useVector {
		semanticSource = "json_cosine"
		if useDuckDBVector {
			semanticSource = duckDBSemanticSource
		}
	}

	filterQuery := query
	if eligible != nil {
		filterQuery.TopicID = ""
	}
	where, args := searchFilterWhere(filterQuery)
	selectQuery := fmt.Sprintf(`SELECT t.id, t.title, c.search_text, t.path, c.tags, coalesce(t.topic_ids, ''), t.updated_at, coalesce(t.indexed_revision_id,'')
		FROM thoughts t JOIN thought_contents c ON t.id = c.thought_id
		WHERE %s
		ORDER BY t.updated_at DESC`, where)
	rows, err := s.db.QueryContext(ctx, selectQuery, args...)
	if err != nil {
		return models.SearchResponse{}, err
	}
	defer rows.Close()

	items := []models.SearchResult{}
	for rows.Next() {
		var item models.SearchResult
		var searchText string
		var tags string
		var topicIDs string
		var updatedAt time.Time
		if err := rows.Scan(&item.ThoughtID, &item.Title, &searchText, &item.Path, &tags, &topicIDs, &updatedAt, &item.IndexedRevisionID); err != nil {
			return models.SearchResponse{}, err
		}
		if eligible != nil {
			l, ok := eligible[item.ThoughtID]
			if !ok {
				continue
			}
			item.Path = l.Placement.ThoughtPath
		}
		item.VersionKind = "working"
		item.Snippet = snippet(searchText, query.Query)
		item.KeywordScore = keywordScore(searchText, query.Query)
		if useFTS && trimmedQuery != "" {
			item.KeywordScore = ftsScores[item.ThoughtID]
		}
		if trimmedQuery != "" && !useVector && item.KeywordScore <= 0 {
			continue
		}
		if useDuckDBVector {
			score, ok := semanticScores[item.ThoughtID]
			if ok {
				item.SemanticScore = score
			} else {
				embedding := s.embeddingForThought(ctx, item.ThoughtID, query.EmbeddingModel)
				item.SemanticScore = semanticScore(query.QueryVector, embedding.Vector, query.EmbeddingModel, embedding.Model)
			}
		} else if useVector {
			embedding := s.embeddingForThought(ctx, item.ThoughtID, query.EmbeddingModel)
			item.SemanticScore = semanticScore(query.QueryVector, embedding.Vector, query.EmbeddingModel, embedding.Model)
		}
		item.RecencyScore = recencyScore(updatedAt)
		weights := models.SearchWeights{}
		item.Score, weights = scoreWithWeights(mode, item.KeywordScore, item.SemanticScore, item.RecencyScore, useVector, query.Weights)
		item.Tags = splitCSV(tags)
		item.Topics = splitCSV(topicIDs)
		item.Explain = explainSearchResult(query, mode, sortMode, weights, keywordSource, semanticSource, item)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return models.SearchResponse{}, err
	}
	if s.root != "" && query.Scope == "topic" {
		if err := s.refreshTopicSnapshots(ctx, query.TopicID); err != nil {
			return models.SearchResponse{}, err
		}
		snapshots, err := s.searchTopicSnapshots(ctx, query, mode, useVector)
		if err != nil {
			return models.SearchResponse{}, err
		}
		items = append(items, snapshots...)
	}
	sortSearchResults(items, sortMode)
	total := len(items)
	start := offset
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	items = items[start:end]
	return models.SearchResponse{
		Items:          items,
		Page:           page,
		PageSize:       pageSize,
		Total:          total,
		SemanticActive: useVector,
	}, nil
}

func (s *Store) GetSearchPreview(ctx context.Context, thoughtID string) (models.SearchResult, error) {
	thoughtID = strings.TrimSpace(thoughtID)
	if thoughtID == "" {
		return models.SearchResult{}, errors.New("thought id is required")
	}
	row := s.db.QueryRowContext(ctx, `SELECT t.id, t.title, c.search_text, t.path, c.tags, coalesce(t.topic_ids, ''), t.updated_at, coalesce(t.indexed_revision_id,'')
		FROM thoughts t JOIN thought_contents c ON t.id = c.thought_id
		WHERE t.id = ?`, thoughtID)
	var item models.SearchResult
	var searchText string
	var tags string
	var topicIDs string
	var updatedAt time.Time
	if err := row.Scan(&item.ThoughtID, &item.Title, &searchText, &item.Path, &tags, &topicIDs, &updatedAt, &item.IndexedRevisionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return models.SearchResult{}, os.ErrNotExist
		}
		return models.SearchResult{}, err
	}
	item.VersionKind = "working"
	item.Snippet = snippet(searchText, "")
	item.RecencyScore = recencyScore(updatedAt)
	item.Tags = splitCSV(tags)
	item.Topics = splitCSV(topicIDs)
	return item, nil
}

func (s *Store) embeddingForThought(ctx context.Context, thoughtID string, model string) models.EmbeddingRecord {
	record, _ := s.GetEmbedding(ctx, thoughtID, model)
	return record
}

func (s *Store) GetEmbedding(ctx context.Context, thoughtID string, model string) (models.EmbeddingRecord, bool) {
	where := "thought_id = ?"
	args := []any{thoughtID}
	if strings.TrimSpace(model) != "" {
		where += " AND model = ?"
		args = append(args, model)
	}
	row := s.db.QueryRowContext(ctx, `SELECT thought_id, model, dimension, vector, content_hash, created_at
		FROM thought_embeddings WHERE `+where+` ORDER BY created_at DESC LIMIT 1`, args...)
	var record models.EmbeddingRecord
	var raw string
	if err := row.Scan(&record.ThoughtID, &record.Model, &record.Dimension, &raw, &record.ContentHash, &record.CreatedAt); err != nil {
		return models.EmbeddingRecord{}, false
	}
	_ = json.Unmarshal([]byte(raw), &record.Vector)
	if len(record.Vector) == 0 {
		return models.EmbeddingRecord{}, false
	}
	return record, true
}

func (s *Store) SemanticScores(ctx context.Context, queryVector []float64, model string, limit int) (map[string]float64, string, bool) {
	if s.root != "" {
		response, e := s.Search(ctx, models.SearchQuery{Scope: "global", Mode: "semantic", QueryVector: queryVector, EmbeddingModel: model, PageSize: 100})
		if e != nil {
			return nil, "", false
		}
		out := map[string]float64{}
		for i, item := range response.Items {
			if limit > 0 && i >= limit {
				break
			}
			out[item.ThoughtID] = item.SemanticScore
		}
		return out, "eligible_cosine", true
	}
	scores, ok, source := s.semanticScoresFromDuckDB(ctx, queryVector, model, limit)
	return scores, source, ok
}

func buildSearchText(thought models.Thought, content models.ThoughtContent) string {
	parts := []string{
		thought.UserTitle,
		thought.ExtractedTitle,
		thought.Summary,
		strings.Join(thought.UserTags, " "),
		strings.Join(thought.AITags, " "),
		strings.Join(thought.TopicIDs, " "),
		content.Original,
		content.ExtractedContent,
		content.AINotes,
		content.Links,
	}
	return strings.Join(parts, "\n")
}

func snippet(text string, query string) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= 240 {
		return text
	}
	lower := strings.ToLower(text)
	q := strings.ToLower(strings.TrimSpace(query))
	if q != "" {
		idx := strings.Index(lower, q)
		if idx > 0 {
			start := idx - 80
			if start < 0 {
				start = 0
			}
			end := start + 240
			if end > len(text) {
				end = len(text)
			}
			return text[start:end]
		}
	}
	return text[:240]
}

func keywordScore(text string, query string) float64 {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return 0.5
	}
	lower := strings.ToLower(text)
	if !strings.Contains(lower, q) {
		return 0
	}
	count := strings.Count(lower, q)
	score := 0.5 + float64(count)*0.1
	if score > 1 {
		return 1
	}
	return score
}

func semanticScore(queryVector []float64, thoughtVector []float64, queryModel string, thoughtModel string) float64 {
	if len(queryVector) == 0 || len(thoughtVector) == 0 {
		return 0
	}
	if queryModel != "" && thoughtModel != "" && queryModel != thoughtModel {
		return 0
	}
	score := cosine(queryVector, thoughtVector)
	if score < 0 {
		return 0
	}
	return score
}

func cosine(left []float64, right []float64) float64 {
	if len(left) == 0 || len(left) != len(right) {
		return 0
	}
	dot := 0.0
	leftNorm := 0.0
	rightNorm := 0.0
	for idx := range left {
		dot += left[idx] * right[idx]
		leftNorm += left[idx] * left[idx]
		rightNorm += right[idx] * right[idx]
	}
	if leftNorm == 0 || rightNorm == 0 {
		return 0
	}
	return dot / (math.Sqrt(leftNorm) * math.Sqrt(rightNorm))
}

func recencyScore(updatedAt time.Time) float64 {
	if updatedAt.IsZero() {
		return 0
	}
	age := time.Since(updatedAt)
	if age < 0 {
		return 1
	}
	return 1 / (1 + age.Hours()/24/30)
}

func combinedScore(mode string, keyword float64, semantic float64, recency float64, useVector bool) float64 {
	switch mode {
	case "semantic":
		return semantic*0.9 + recency*0.1
	case "hybrid":
		if useVector {
			return keyword*0.45 + semantic*0.45 + recency*0.10
		}
		return keyword
	default:
		return keyword
	}
}

func splitCSV(value string) []string {
	ret := []string{}
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			ret = append(ret, item)
		}
	}
	return ret
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func thoughtRevision(t models.Thought) string {
	if t.Document != nil {
		return t.Document.RevisionID
	}
	return ""
}
