package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
)

func Open(ctx context.Context, cfg appconfig.Config) (*models.Workspace, error) {
	_ = ctx
	rootPath, err := filepath.Abs(cfg.Workspace.ContentDir)
	if err != nil {
		return nil, err
	}
	dataPath, err := appconfig.RuntimeStateDir(cfg)
	if err != nil {
		return nil, err
	}
	objectlocation.For(rootPath).ProtectPrivateRoot(dataPath)
	documentFormatsPath := strings.TrimSpace(cfg.DocumentProfiles.CustomDir)
	if documentFormatsPath == "" {
		documentFormatsPath = filepath.Join(rootPath, "document-formats")
	} else {
		documentFormatsPath, err = filepath.Abs(documentFormatsPath)
		if err != nil {
			return nil, err
		}
	}

	ws := &models.Workspace{
		ID:                  "local",
		RootPath:            rootPath,
		ThoughtsPath:        filepath.Join(rootPath, "thoughts"),
		TopicsPath:          filepath.Join(rootPath, "topics"),
		AttachmentsPath:     filepath.Join(rootPath, "attachments"),
		RuntimePath:         dataPath,
		JobsPath:            filepath.Join(dataPath, "jobs"),
		ScratchpadPath:      filepath.Join(rootPath, ".scratchpad"),
		DocumentFormatsPath: documentFormatsPath,
		GitEnabled:          cfg.GitSync.Enabled,
		CreatedAt:           time.Now().UTC(),
	}

	dirs := []string{
		ws.RootPath,
		ws.ThoughtsPath,
		ws.TopicsPath,
		ws.AttachmentsPath,
		ws.RuntimePath,
		ws.JobsPath,
		ws.ScratchpadPath,
		ws.DocumentFormatsPath,
		filepath.Join(ws.RuntimePath, "logs"),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if err := ensurePrivateIgnores(ws); err != nil {
		return nil, err
	}
	// Sweep any *.tmp leftovers from a previous crash of WriteThought.
	// The in-memory thoughtlock resets on restart, so the lock map is
	// consistent — the only thing that could be stale is a temp file
	// from a writer that died between os.WriteFile and os.Rename.
	if err := sweepOrphanTempFiles(ws.ThoughtsPath); err != nil {
		return nil, err
	}
	return ws, nil
}

// sweepOrphanTempFiles removes any *.tmp leftovers under dir. It is the
// startup counterpart to the tmp+rename atomic write pattern used by
// markdown.WriteThought: a process that crashes between os.WriteFile
// and os.Rename leaves a *.tmp file that no reader will pick up. We
// keep this helper here (rather than in markdown) to avoid an import
// cycle with workspace.EnsureInside.
func sweepOrphanTempFiles(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var firstErr error
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if !strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
		return nil
	})
	if err != nil && firstErr == nil {
		return err
	}
	return firstErr
}

func EnsureInside(rootPath, targetPath string) error {
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || len(rel) >= 3 && rel[:3] == "../" {
		return os.ErrPermission
	}
	return nil
}

// EnsureNoSymlinks rejects linked files and directories inside a workspace.
func EnsureNoSymlinks(rootPath, targetPath string) error {
	if err := EnsureInside(rootPath, targetPath); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(rootPath)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}
	for cursor := absTarget; ; cursor = filepath.Dir(cursor) {
		info, e := os.Lstat(cursor)
		if e == nil && info.Mode()&os.ModeSymlink != 0 {
			return os.ErrPermission
		}
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if cursor == absRoot || filepath.Dir(cursor) == cursor {
			break
		}
	}
	return nil
}

const writableProbeCacheTTL = 15 * time.Second

var writableProbeCache sync.Map

func RuntimeStatus(ws *models.Workspace) models.WorkspaceRuntimeStatus {
	status := models.WorkspaceRuntimeStatus{Status: "degraded"}
	if ws == nil {
		status.Error = "workspace is not ready"
		return status
	}
	status.ID = ws.ID
	status.RootPath = ws.RootPath
	status.ThoughtsPath = ws.ThoughtsPath
	status.TopicsPath = ws.TopicsPath
	status.AttachmentsPath = ws.AttachmentsPath
	status.RuntimePath = ws.RuntimePath
	status.JobsPath = ws.JobsPath
	status.ScratchpadPath = ws.ScratchpadPath
	status.DocumentFormatsPath = ws.DocumentFormatsPath
	status.GitEnabled = ws.GitEnabled
	cacheKey := filepath.Clean(ws.RuntimePath)
	if cached, ok := writableProbeCache.Load(cacheKey); ok {
		if checkedAt, ok := cached.(time.Time); ok && time.Since(checkedAt) < writableProbeCacheTTL {
			if info, err := os.Stat(ws.RuntimePath); err == nil && info.IsDir() && info.Mode().Perm()&0o200 != 0 {
				status.Writable = true
				status.Status = "ready"
				return status
			}
			writableProbeCache.Delete(cacheKey)
		}
	}
	if err := os.MkdirAll(ws.RuntimePath, 0o755); err != nil {
		status.Error = err.Error()
		return status
	}
	tmp, err := os.CreateTemp(ws.RuntimePath, ".status-*.tmp")
	if err != nil {
		status.Error = err.Error()
		return status
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpPath)
	writableProbeCache.Store(cacheKey, time.Now())
	status.Writable = true
	status.Status = "ready"
	return status
}
