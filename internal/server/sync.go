package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"azure-cost-export/internal/azure"
	"azure-cost-export/internal/collect"
	"azure-cost-export/internal/store"
)

// syncStatus is what the app shows while data loads.
type syncStatus struct {
	Running    bool      `json:"running"`
	Phase      string    `json:"phase"` // inventory, costs, metrics, done
	Done       int       `json:"done"`
	Total      int       `json:"total"`
	Log        []string  `json:"log"`
	Warnings   []string  `json:"warnings"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

type syncJob struct {
	mu     sync.Mutex
	st     syncStatus
	cancel context.CancelFunc
}

// snapshot returns a copy of the progress so far, safe to read while the load continues.
func (j *syncJob) snapshot() syncStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	st := j.st
	st.Log = append([]string{}, j.st.Log...)
	st.Warnings = append([]string{}, j.st.Warnings...)
	return st
}

// update changes the progress. f makes the change while the lock is held, so two
// goroutines cannot do it at once.
func (j *syncJob) update(f func(*syncStatus)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f(&j.st)
}

// Write takes log lines, so the job's logger shows in the app.
func (j *syncJob) Write(p []byte) (int, error) {
	j.update(func(st *syncStatus) {
		for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
			st.Log = append(st.Log, line)
			if strings.Contains(line, "level=WARN") {
				st.Warnings = append(st.Warnings, line)
			}
		}
		if n := len(st.Log); n > 300 {
			st.Log = st.Log[n-300:]
		}
		if n := len(st.Warnings); n > 100 {
			st.Warnings = st.Warnings[n-100:]
		}
	})
	return len(p), nil
}

// cancelSync tells the running load to stop, if there is one.
func (s *Server) cancelSync() {
	s.mu.Lock()
	j := s.sync
	s.mu.Unlock()
	if j != nil && j.cancel != nil {
		j.cancel()
	}
}

// handleSyncStart starts loading data and answers straight away. The load runs in the
// background: "go func()" starts a goroutine, a lightweight thread. Only one load runs at
// a time.
func (s *Server) handleSyncStart(w http.ResponseWriter, r *http.Request) {
	client, err := s.azureClient()
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	s.mu.Lock()
	if s.sync != nil && s.sync.snapshot().Running {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, errors.New("data is already loading"))
		return
	}
	cfg := s.cfg
	if len(cfg.Subscriptions) == 0 {
		s.mu.Unlock()
		writeError(w, http.StatusBadRequest, errors.New("choose subscriptions first"))
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &syncJob{cancel: cancel, st: syncStatus{Running: true, Phase: "inventory", StartedAt: time.Now()}}
	s.sync = job
	s.mu.Unlock()

	go func() {
		defer cancel()
		err := s.runSync(ctx, job, client, cfg)
		job.update(func(st *syncStatus) {
			st.Running = false
			st.FinishedAt = time.Now()
			if err != nil {
				st.Error = friendly(err)
				if errors.Is(err, context.Canceled) {
					st.Error = "Stopped."
				}
			} else {
				st.Phase = "done"
			}
		})
		if err == nil {
			s.mu.Lock()
			s.cfg.LastSync = time.Now()
			s.saveConfig()
			s.mu.Unlock()
		}
	}()
	writeJSON(w, job.snapshot())
}

// handleSyncStatus reports progress. The app asks every second and a half during a load.
func (s *Server) handleSyncStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j := s.sync
	s.mu.Unlock()
	if j == nil {
		writeJSON(w, syncStatus{Log: []string{}, Warnings: []string{}})
		return
	}
	writeJSON(w, j.snapshot())
}

// handleSyncCancel is the app's Stop button.
func (s *Server) handleSyncCancel(w http.ResponseWriter, r *http.Request) {
	s.cancelSync()
	writeJSON(w, map[string]bool{"ok": true})
}

// costScopeWorkers is how many subscriptions' cost reports are generated at once when
// there is no billing account to read them all in one.
const costScopeWorkers = 4

// runSync is the load itself: inventory, then costs, then metrics. A subscription whose
// costs cannot be read becomes a warning; if none can be read, the load fails. Costs are
// read by up to four goroutines, which take scopes from a channel (next), a queue
// goroutines share.
func (s *Server) runSync(ctx context.Context, job *syncJob, client *azure.Client, cfg Config) error {
	log := slog.New(slog.NewTextHandler(multiWriter{job, os.Stderr}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// A client of the job's own, so its retries show in the job's log.
	jobClient := s.newClient(s.credential(), log)
	jobClient.TenantID = client.TenantID
	c := &collect.Collector{Azure: jobClient, Store: s.store, Log: log}

	ids := make([]string, len(cfg.Subscriptions))
	for i, sub := range cfg.Subscriptions {
		ids[i] = sub.ID
	}
	if err := s.store.SetSelectedSubscriptions(ctx, ids); err != nil {
		return err
	}

	// 1. Inventory: resources, subscriptions and Advisor, for the chosen subscriptions.
	job.update(func(st *syncStatus) { st.Phase, st.Done, st.Total = "inventory", 0, 3 })
	if err := c.Inventory(ctx, azure.GraphScope{Subscriptions: ids}); err != nil {
		return fmt.Errorf("inventory: %w", err)
	}
	job.update(func(st *syncStatus) { st.Done = 3 })

	// 2. Costs: one billing account, or each subscription.
	now := time.Now().UTC()
	last := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	first := last.AddDate(0, -(max(cfg.Months, 1) - 1), 0)
	var scopes []string
	if cfg.CostSource == "billing" {
		scopes = []string{cfg.BillingScope}
	} else {
		for _, id := range ids {
			scopes = append(scopes, "/subscriptions/"+id)
		}
	}
	keys := make([]string, len(scopes))
	for i, sc := range scopes {
		keys[i] = store.ScopeKey(sc)
	}
	if err := s.store.PruneCostScopes(keys); err != nil {
		return err
	}
	job.update(func(st *syncStatus) { st.Phase, st.Done, st.Total = "costs", 0, len(scopes) })
	var (
		next   = make(chan string)
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []string
	)
	for range min(costScopeWorkers, len(scopes)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for scope := range next {
				err := c.LoadCosts(ctx, scope, "ActualCost", first, last)
				if err != nil && ctx.Err() == nil {
					log.Warn("could not read costs", "scope", scope, "err", friendly(err))
					mu.Lock()
					failed = append(failed, scope)
					mu.Unlock()
				}
				job.update(func(st *syncStatus) { st.Done++ })
			}
		}()
	}
	for _, sc := range scopes {
		if ctx.Err() != nil {
			break
		}
		next <- sc
	}
	close(next)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failed) == len(scopes) {
		return errors.New("could not read cost data for any scope: check that your account has Cost Management Reader (or billing reader) access")
	}
	if _, err := s.store.RebuildCosts(ctx); err != nil {
		return err
	}

	// 3. Metrics for the resources just inventoried.
	job.update(func(st *syncStatus) { st.Phase, st.Done, st.Total = "metrics", 0, 1 })
	if err := c.Metrics(ctx, collect.MetricsOptions{
		Days: cfg.MetricDays, Interval: "P1D", Workers: 8, Specs: collect.DefaultMetricSpecs,
	}); err != nil {
		return fmt.Errorf("metrics: %w", err)
	}
	job.update(func(st *syncStatus) { st.Done = 1 })
	return nil
}

// credential is the current sign-in, or nil when signed out.
func (s *Server) credential() azcore.TokenCredential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cred
}

type multiWriter struct {
	a, b interface{ Write([]byte) (int, error) }
}

// Write sends the same text to both places: the app's log and the engine's log file.
func (m multiWriter) Write(p []byte) (int, error) {
	m.a.Write(p)
	return m.b.Write(p)
}
