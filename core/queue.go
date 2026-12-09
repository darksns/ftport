package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobDone      JobStatus = "done"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

type Job struct {
	ID        string   `json:"id"`
	SiteID    string   `json:"siteId"`
	SiteName  string   `json:"siteName"`
	Direction string   `json:"direction"` // upload | download | sync-up | sync-down
	Policy    Policy   `json:"policy,omitempty"`
	Delete    bool     `json:"delete,omitempty"`  // sync: remove extra files on the destination
	Exclude   []string `json:"exclude,omitempty"` // sync: name patterns to skip
	// Approved lists the deletions of the preview the user accepted
	// (DeleteKeys); a sync with Delete stops if its plan has others.
	Approved   []string  `json:"-"`
	Local      string    `json:"local"`
	Remote     string    `json:"remote"`
	Status     JobStatus `json:"status"`
	Bytes      int64     `json:"bytes"`
	Total      int64     `json:"total"`
	Files      int       `json:"files"`
	TotalFiles int       `json:"totalFiles"`
	Current    string    `json:"current,omitempty"`
	Error      string    `json:"error,omitempty"`
	Created    time.Time `json:"created"`
	Finished   time.Time `json:"finished,omitempty"`

	cancel context.CancelFunc
	ctx    context.Context
}

// Queue runs transfers with a fixed number of workers. Each worker keeps one
// connection per site open while there is work.
type Queue struct {
	mu       sync.Mutex
	jobs     []*Job
	wake     chan struct{}
	workers  int // wanted
	running  int // started and not yet stopped
	OnChange func(Job)
	Password func(siteID string) string // optional session password provider
}

func NewQueue(workers int) *Queue {
	q := &Queue{wake: make(chan struct{}, 1)}
	q.SetWorkers(workers)
	return q
}

// SetWorkers changes the number of parallel transfers. Extra workers stop
// after their current job.
func (q *Queue) SetWorkers(n int) {
	if n < 1 {
		n = 1
	}
	q.mu.Lock()
	q.workers = n
	for q.running < n {
		q.running++
		go q.worker()
	}
	q.mu.Unlock()
	q.poke()
}

func (q *Queue) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// retire reports whether this worker is one too many, and if so counts it
// as stopped.
func (q *Queue) retire() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running > q.workers {
		q.running--
		return true
	}
	return false
}

func (q *Queue) Add(site *Site, direction, local, remote string, policy Policy) Job {
	return q.AddJob(&Job{SiteID: site.ID, SiteName: site.FullPath(), Direction: direction, Local: local, Remote: remote, Policy: policy})
}

func (q *Queue) AddJob(j *Job) Job {
	j.ID, j.Status, j.Created = NewID(), JobQueued, time.Now()
	q.mu.Lock()
	q.jobs = append(q.jobs, j)
	snap := *j
	q.mu.Unlock()
	q.emit(snap)
	q.poke()
	return snap
}

func (q *Queue) Jobs() []Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Job, len(q.jobs))
	for i, j := range q.jobs {
		out[i] = *j
	}
	return out
}

func (q *Queue) Cancel(id string) {
	q.mu.Lock()
	var snap *Job
	for _, j := range q.jobs {
		if j.ID == id {
			if j.Status == JobQueued {
				j.Status = JobCancelled
				j.Finished = time.Now()
				s := *j
				snap = &s
			} else if j.Status == JobRunning && j.cancel != nil {
				j.cancel()
			}
		}
	}
	q.mu.Unlock()
	if snap != nil {
		q.emit(*snap)
	}
}

func (q *Queue) Retry(id string) {
	q.mu.Lock()
	var snap *Job
	for _, j := range q.jobs {
		if j.ID == id && (j.Status == JobFailed || j.Status == JobCancelled) {
			j.Status, j.Error, j.Bytes, j.Files = JobQueued, "", 0, 0
			s := *j
			snap = &s
		}
	}
	q.mu.Unlock()
	if snap != nil {
		q.emit(*snap)
		q.poke()
	}
}

// ClearFinished removes done/failed/cancelled jobs from the list.
func (q *Queue) ClearFinished() {
	q.mu.Lock()
	out := q.jobs[:0]
	for _, j := range q.jobs {
		if j.Status == JobQueued || j.Status == JobRunning {
			out = append(out, j)
		}
	}
	q.jobs = out
	q.mu.Unlock()
}

func (q *Queue) emit(j Job) {
	if q.OnChange != nil {
		q.OnChange(j)
	}
}

func (q *Queue) next() *Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.Status == JobQueued {
			// the context is made here, with the status: a Cancel between
			// next and run must find something to cancel
			j.Status = JobRunning
			j.ctx, j.cancel = context.WithCancel(context.Background())
			return j
		}
	}
	return nil
}

func (q *Queue) worker() {
	conns := map[string]Client{}
	closeAll := func() {
		for k, c := range conns {
			c.Close()
			delete(conns, k)
		}
	}
	for {
		if q.retire() {
			closeAll()
			q.poke() // other idle workers may have to stop too
			return
		}
		j := q.next()
		if j == nil {
			closeAll()
			<-q.wake
			continue
		}
		q.poke() // there may be more queued work for idle workers
		q.run(j, conns)
		q.poke() // let other workers pick up queued work too
	}
}

func (q *Queue) run(j *Job, conns map[string]Client) {
	q.mu.Lock()
	ctx, cancel := j.ctx, j.cancel
	snap := *j
	q.mu.Unlock()
	q.emit(snap)

	err := func() error {
		st, err := LoadStore()
		if err != nil {
			return err
		}
		site, err := st.Find(j.SiteID)
		if err != nil {
			return err
		}
		c := conns[site.ID]
		if c != nil && !Refresh(c, site) { // the site now points elsewhere
			c.Close()
			delete(conns, site.ID)
			c = nil
		}
		if c == nil {
			pw := ""
			if q.Password != nil {
				pw = q.Password(site.ID)
			}
			c, err = Connect(site, pw)
			if err != nil {
				return err
			}
			conns[site.ID] = c
		}
		last := time.Time{}
		prog := func(done, total int64, df, tf int, cur string) {
			q.mu.Lock()
			j.Bytes, j.Total, j.Files, j.TotalFiles, j.Current = done, total, df, tf, cur
			s := *j
			q.mu.Unlock()
			if time.Since(last) > 150*time.Millisecond {
				last = time.Now()
				q.emit(s)
			}
		}
		opts := Opts{Policy: j.Policy, Atomic: LoadSettings().AtomicUploads}
		switch j.Direction {
		case "upload":
			err = UploadInto(ctx, c, j.Local, j.Remote, opts, prog) // Remote is the destination folder
		case "download": // Local is the destination folder
			err = DownloadInto(ctx, c, j.Remote, j.Local, opts, prog)
		case "sync-up", "sync-down":
			var items []Item
			items, err = PlanSync(c, j.Local, j.Remote, strings.TrimPrefix(j.Direction, "sync-"), j.Delete, j.Exclude)
			if bad := UnapprovedDeletes(items, j.Approved); err == nil && j.Delete && len(bad) > 0 {
				_, rel, _ := strings.Cut(bad[0], " ")
				err = fmt.Errorf("dopo l'anteprima sono cambiati i file da eliminare (%d non previsti, es. %s): rifai l'anteprima", len(bad), rel)
			}
			if err == nil {
				opts.History = HistSyncUp
				if j.Direction == "sync-down" {
					opts.History = HistSyncDown
				}
				err = Run(ctx, c, items, opts, prog)
			}
		default:
			err = fmt.Errorf("unknown job type %q", j.Direction)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			// connection may be broken: drop it so the next job reconnects
			c.Close()
			delete(conns, site.ID)
		}
		return err
	}()
	cancel()

	q.mu.Lock()
	j.cancel, j.ctx = nil, nil
	j.Finished = time.Now()
	j.Current = ""
	switch {
	case err == nil:
		j.Status = JobDone
	case errors.Is(err, context.Canceled):
		j.Status = JobCancelled
	default:
		j.Status = JobFailed
		j.Error = err.Error()
	}
	snap = *j
	q.mu.Unlock()
	q.emit(snap)
}
