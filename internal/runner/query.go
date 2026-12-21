package runner

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

// ListFilter selects jobs for List.
type ListFilter struct {
	Caller   string
	CallerID string
	Status   string
	Active   bool
	Limit    int
}

// List returns jobs matching f, newest first.
func (s *Service) List(f ListFilter) ([]*job.Job, error) {
	jobs, err := s.Store.List()
	if err != nil {
		return nil, err
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].ID > jobs[b].ID })
	var out []*job.Job
	for _, j := range jobs {
		switch {
		case f.Caller != "" && j.Caller != f.Caller,
			f.CallerID != "" && j.CallerID != f.CallerID,
			f.Status != "" && string(j.Status) != f.Status,
			f.Active && !j.Status.Active():
			continue
		}
		out = append(out, j)
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out, nil
}

// Result returns the job outcome in the webhook payload shape.
func (s *Service) Result(id string) (webhook.Payload, error) {
	j, err := s.Store.Load(id)
	if err != nil {
		return webhook.Payload{}, err
	}
	return webhook.BuildPayload("job.result", j, s.Cfg.HostLabel), nil
}

// Tail renders the last n events of the job's current attempt. With raw set,
// it prints the last n raw log lines instead.
func (s *Service) Tail(id string, n int, raw bool, w io.Writer) error {
	j, err := s.Store.Load(id)
	if err != nil {
		return err
	}
	f, err := os.Open(j.LogPath)
	if err != nil {
		if os.IsNotExist(err) {
			_, err = fmt.Fprintf(w, "no output yet (status %s)\n", j.Status)
		}
		return err
	}
	defer f.Close()
	if raw {
		return tailRaw(f, n, w)
	}
	adapter, err := s.Engines.Get(j.Engine)
	if err != nil {
		return err
	}
	if err := adapter.Tail(f, w, n); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "-- job %s: %s (attempt %d)\n", j.ID, j.Status, j.Attempt)
	return err
}

func tailRaw(r io.Reader, n int, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	var ring []string
	for sc.Scan() {
		ring = append(ring, sc.Text())
		if len(ring) > n {
			ring = ring[1:]
		}
	}
	for _, l := range ring {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	return sc.Err()
}
