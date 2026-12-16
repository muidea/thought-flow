package jobstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"thoughtflow/internal/pkg/models"
)

const writableProbeCacheTTL = 15 * time.Second

type Store struct {
	rootPath       string
	mu             *sync.RWMutex
	probeMu        sync.Mutex
	lastWritableAt time.Time
}

var storeLocks sync.Map

func New(rootPath string) *Store {
	absolute, _ := filepath.Abs(rootPath)
	lock, _ := storeLocks.LoadOrStore(absolute, &sync.RWMutex{})
	return &Store{rootPath: rootPath, mu: lock.(*sync.RWMutex)}
}

func (s *Store) RuntimeStatus() models.BackgroundRuntimeStatus {
	status := models.BackgroundRuntimeStatus{Status: "degraded"}
	if s == nil || s.rootPath == "" {
		status.Error = "job store is not ready"
		return status
	}
	status.JobsPath = s.rootPath
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if !s.lastWritableAt.IsZero() && time.Since(s.lastWritableAt) < writableProbeCacheTTL {
		if info, err := os.Stat(s.rootPath); err == nil && info.IsDir() && info.Mode().Perm()&0o200 != 0 {
			status.Writable = true
			status.Status = "ready"
			return status
		}
		s.lastWritableAt = time.Time{}
	}
	if err := os.MkdirAll(s.rootPath, 0o755); err != nil {
		status.Error = err.Error()
		return status
	}
	tmp, err := os.CreateTemp(s.rootPath, ".status-*.tmp")
	if err != nil {
		status.Error = err.Error()
		return status
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpPath)
	s.lastWritableAt = time.Now()
	status.Writable = true
	status.Status = "ready"
	return status
}

func (s *Store) Create(jobType, resourceType, resourceID, message string) (models.Job, error) {
	return s.CreateWithMaxAttempts(jobType, resourceType, resourceID, message, 1)
}

func (s *Store) CreateWithMaxAttempts(jobType, resourceType, resourceID, message string, maxAttempts int) (models.Job, error) {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	now := time.Now().UTC()
	job := models.Job{
		ID:           models.NewJobID(jobType, now),
		Type:         jobType,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Status:       models.JobStatusQueued,
		MaxAttempts:  maxAttempts,
		Message:      message,
		CreatedAt:    now,
	}
	return job, s.Save(job)
}

func (s *Store) Save(job models.Job) error {
	if err := os.MkdirAll(s.rootPath, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(s.rootPath, ".job-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.rootPath, job.ID+".json"))
}

func (s *Store) Get(jobID string) (models.Job, error) {
	if jobID == "" {
		return models.Job{}, errors.New("job id is required")
	}
	s.mu.RLock()
	raw, err := os.ReadFile(filepath.Join(s.rootPath, jobID+".json"))
	s.mu.RUnlock()
	if err != nil {
		return models.Job{}, err
	}
	var job models.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		return models.Job{}, err
	}
	return job, nil
}

func (s *Store) List() ([]models.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return []models.Job{}, nil
	}
	if err != nil {
		return nil, err
	}
	jobs := []models.Job{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.rootPath, entry.Name()))
		if err != nil {
			return nil, err
		}
		var job models.Job
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(left, right int) bool {
		if jobs[left].CreatedAt.Equal(jobs[right].CreatedAt) {
			return jobs[left].ID < jobs[right].ID
		}
		return jobs[left].CreatedAt.Before(jobs[right].CreatedAt)
	})
	return jobs, nil
}

func (s *Store) RecentByResource(resourceID string, limit int) ([]models.Job, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return []models.Job{}, nil
	}
	jobs, err := s.List()
	if err != nil {
		return nil, err
	}
	ret := []models.Job{}
	for _, job := range jobs {
		if job.ResourceID == resourceID {
			ret = append(ret, job)
		}
	}
	sort.Slice(ret, func(left, right int) bool {
		if ret[left].CreatedAt.Equal(ret[right].CreatedAt) {
			return ret[left].ID > ret[right].ID
		}
		return ret[left].CreatedAt.After(ret[right].CreatedAt)
	})
	if limit > 0 && len(ret) > limit {
		ret = ret[:limit]
	}
	return ret, nil
}

func (s *Store) MarkRunning(job models.Job) (models.Job, error) {
	now := time.Now().UTC()
	job.Status = models.JobStatusRunning
	if job.StartedAt == nil {
		job.StartedAt = &now
	}
	job.Attempt++
	job.Progress = 0.1
	job.Error = nil
	return job, s.Save(job)
}

func (s *Store) UpdateProgress(job models.Job, progress float64, message string) (models.Job, error) {
	if progress < 0 {
		progress = 0
	}
	if progress > 1 {
		progress = 1
	}
	job.Progress = progress
	if message != "" {
		job.Message = message
	}
	return job, s.Save(job)
}

func (s *Store) MarkRetrying(job models.Job, errRef models.ErrorRef, message string) (models.Job, error) {
	job.Status = models.JobStatusRetrying
	job.Error = &errRef
	job.Progress = 0
	if message != "" {
		job.Message = message
	}
	return job, s.Save(job)
}

func (s *Store) MarkSucceeded(job models.Job, message string) (models.Job, error) {
	now := time.Now().UTC()
	job.Status = models.JobStatusSucceeded
	job.Message = message
	job.Progress = 1
	job.FinishedAt = &now
	job.Error = nil
	return job, s.Save(job)
}

func (s *Store) MarkFailed(job models.Job, errRef models.ErrorRef) (models.Job, error) {
	now := time.Now().UTC()
	job.Status = models.JobStatusFailed
	job.Error = &errRef
	job.FinishedAt = &now
	return job, s.Save(job)
}

func (s *Store) MarkCanceled(job models.Job, message string) (models.Job, error) {
	now := time.Now().UTC()
	job.Status = models.JobStatusCanceled
	if message != "" {
		job.Message = message
	}
	job.FinishedAt = &now
	return job, s.Save(job)
}
