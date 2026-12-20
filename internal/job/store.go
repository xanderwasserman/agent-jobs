package job

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
)

// File names inside a job directory.
const (
	FileJob        = "job.json"
	FileLock       = ".lock"
	FileWebhookKey = "webhook.key"
	FileWorkerLog  = "runner.log"
)

// ErrNotFound reports that a job does not exist.
var ErrNotFound = errors.New("job not found")

// Store persists jobs as JSON files in per-job directories.
type Store struct {
	Root string
}

// NewStore creates the store layout under root with private permissions.
func NewStore(root string) (*Store, error) {
	for _, d := range []string{root, filepath.Join(root, "jobs"), filepath.Join(root, "locks"), filepath.Join(root, "requests")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	return &Store{Root: root}, nil
}

// LocksDir is where scheduling locks live.
func (s *Store) LocksDir() string { return filepath.Join(s.Root, "locks") }

// Dir returns the directory of job id.
func (s *Store) Dir(id string) string { return filepath.Join(s.Root, "jobs", id) }

// Path returns the path of a file inside the job directory.
func (s *Store) Path(id, name string) string { return filepath.Join(s.Dir(id), name) }

// Create writes a new job directory and record. It fails if the id exists.
func (s *Store) Create(j *Job) error {
	if !ValidID(j.ID) {
		return fmt.Errorf("invalid job id %q", j.ID)
	}
	if err := os.Mkdir(s.Dir(j.ID), 0o700); err != nil {
		return err
	}
	return s.write(j)
}

// Load reads job id.
func (s *Store) Load(id string) (*Job, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("invalid job id %q", id)
	}
	data, err := os.ReadFile(s.Path(id, FileJob))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var j Job
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("decode job %s: %w", id, err)
	}
	return &j, nil
}

// Update loads job id under its lock, applies fn and writes the result
// atomically. If fn returns an error nothing is written.
func (s *Store) Update(id string, fn func(*Job) error) (*Job, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("invalid job id %q", id)
	}
	if _, err := os.Stat(s.Dir(id)); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	lock, err := fileutil.LockFile(s.Path(id, FileLock))
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	j, err := s.Load(id)
	if err != nil {
		return nil, err
	}
	if err := fn(j); err != nil {
		return j, err
	}
	return j, s.write(j)
}

func (s *Store) write(j *Job) error {
	data, err := j.MarshalIndent()
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(s.Path(j.ID, FileJob), append(data, '\n'), 0o600)
}

// List returns all jobs sorted by id, newest last. Unreadable entries are skipped.
func (s *Store) List() ([]*Job, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "jobs"))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && ValidID(e.Name()) && !strings.HasPrefix(e.Name(), ".") {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	jobs := make([]*Job, 0, len(ids))
	for _, id := range ids {
		j, err := s.Load(id)
		if err != nil {
			continue
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// WriteWebhookKey stores the webhook key with mode 0600.
func (s *Store) WriteWebhookKey(id string, key []byte) error {
	return fileutil.WriteAtomic(s.Path(id, FileWebhookKey), key, 0o600)
}

// ReadWebhookKey returns the stored webhook key, or nil if none exists.
func (s *Store) ReadWebhookKey(id string) ([]byte, error) {
	data, err := os.ReadFile(s.Path(id, FileWebhookKey))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// LockRequest locks the idempotency key token and returns the id of the job
// already created for it, or "" if there is none. The caller holds the lock
// while creating the job and recording it with RecordRequest.
func (s *Store) LockRequest(token string) (*fileutil.Lock, string, error) {
	if !ValidID(token) {
		return nil, "", fmt.Errorf("invalid request id %q", token)
	}
	lock, err := fileutil.LockFile(filepath.Join(s.Root, "requests", token+".lock"))
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(filepath.Join(s.Root, "requests", token))
	switch {
	case err == nil:
		return lock, strings.TrimSpace(string(data)), nil
	case errors.Is(err, os.ErrNotExist):
		return lock, "", nil
	default:
		lock.Unlock()
		return nil, "", err
	}
}

// RecordRequest maps the idempotency key token to job id.
func (s *Store) RecordRequest(token, id string) error {
	return fileutil.WriteAtomic(filepath.Join(s.Root, "requests", token), []byte(id+"\n"), 0o600)
}
