// Package collect reads costs, inventory and metrics from Azure into the store.
package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"azure-cost-export/internal/azure"
	"azure-cost-export/internal/store"
)

type Collector struct {
	Azure *azure.Client
	Store *store.Store
	Log   *slog.Logger
}

// ---- Costs ----

// ParseMonth reads YYYY-MM as the first day of that month, in UTC.
func ParseMonth(s string) (time.Time, error) {
	t, err := time.Parse("2006-01", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("month %q: want YYYY-MM", s)
	}
	return t, nil
}

// Costs downloads a cost details report for every month from first to last, replacing
// what was kept for each, then rebuilds the costs table. The current month is read up
// to today.
func (c *Collector) Costs(ctx context.Context, scope, metric string, first, last time.Time) error {
	if err := c.LoadCosts(ctx, scope, metric, first, last); err != nil {
		return err
	}
	n, err := c.Store.RebuildCosts(ctx)
	if err != nil {
		return err
	}
	c.Log.Info("costs table rebuilt", "rows", n)
	return nil
}

// LoadCosts is Costs without rebuilding the costs table, for loading several scopes
// and rebuilding once.
func (c *Collector) LoadCosts(ctx context.Context, scope, metric string, first, last time.Time) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for m := first; !m.After(last); m = m.AddDate(0, 1, 0) {
		if m.After(today) {
			break
		}
		start, end := m, m.AddDate(0, 1, -1)
		if end.After(today) {
			end = today
		}
		period := m.Format("2006-01")
		if err := c.costMonth(ctx, scope, metric, period, start, end); err != nil {
			return fmt.Errorf("%s %s: %w", metric, period, err)
		}
	}
	return nil
}

// costMonth loads one month: it asks Azure for the report, downloads its files to a
// temporary folder, stores them, and deletes the folder.
func (c *Collector) costMonth(ctx context.Context, scope, metric, period string, start, end time.Time) error {
	began := time.Now()
	blobs, err := c.Azure.CostDetails(ctx, scope, metric, start, end)
	if err != nil {
		return err
	}
	key := store.ScopeKey(scope)
	dir, err := c.Store.CostDownloadDir(key, metric, period)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	var files []string
	var bytes int64
	for i, b := range blobs {
		file := filepath.Join(dir, fmt.Sprintf("part-%03d%s", i, blobExt(b.Link)))
		c.Log.Info("downloading cost file", "period", period, "file", i+1, "of", len(blobs), "bytes", b.ByteCount)
		if err := c.Azure.Download(ctx, b.Link, file); err != nil {
			return err
		}
		files = append(files, file)
		bytes += b.ByteCount
	}
	rows, err := c.Store.ImportCostFiles(ctx, key, metric, period, files)
	if err != nil {
		return err
	}
	c.Log.Info("cost month loaded", "metric", metric, "period", period, "files", len(files), "rows", rows,
		"took", time.Since(began).Round(time.Second))
	return c.Store.LogLoad(ctx, "costs", began,
		fmt.Sprintf("scope=%s metric=%s period=%s files=%d bytes=%d rows=%d", scope, metric, period, len(files), bytes, rows))
}

// blobExt is .csv, .csv.gz or .parquet, from a blob link's path.
func blobExt(link string) string {
	p := link
	if u, err := url.Parse(link); err == nil {
		p = u.Path
	}
	p = strings.ToLower(p)
	for _, ext := range []string{".csv.gz", ".parquet", ".csv"} {
		if strings.HasSuffix(p, ext) {
			return ext
		}
	}
	if path.Ext(p) == ".gz" {
		return ".csv.gz"
	}
	return ".csv"
}

// ---- Inventory ----

const (
	resourcesQuery = `resources
| project id, name, type, kind, location, resourceGroup, subscriptionId, tenantId, managedBy, sku, plan, zones, tags, properties
| order by id asc`
	containersQuery = `resourcecontainers
| project id, name, type, location, resourceGroup, subscriptionId, tenantId, tags, properties
| order by id asc`
	advisorQuery = `advisorresources
| where type =~ 'microsoft.advisor/recommendations'
| project id, name, subscriptionId, resourceGroup, properties
| order by id asc`
)

// Inventory replaces the resources, resource containers and Advisor recommendations
// with what Resource Graph has now.
func (c *Collector) Inventory(ctx context.Context, scope azure.GraphScope) error {
	steps := []struct {
		name, query string
		load        func(context.Context, *store.NDJSONWriter, time.Time) (int64, error)
	}{
		{"resource_containers", containersQuery, c.Store.ReplaceContainers},
		{"resources", resourcesQuery, c.Store.ReplaceResources},
		{"advisor_recommendations", advisorQuery, c.Store.ReplaceAdvisor},
	}
	for _, st := range steps {
		began := time.Now()
		w, err := c.Store.CreateRaw("inventory/" + st.name + ".ndjson")
		if err != nil {
			return err
		}
		_, err = c.Azure.Graph(ctx, st.query, scope, w.WriteRaw)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", st.name, err)
		}
		n, err := st.load(ctx, w, began)
		if err != nil {
			return err
		}
		c.Log.Info("inventory loaded", "table", st.name, "rows", n, "took", time.Since(began).Round(time.Second))
		if err := c.Store.LogLoad(ctx, "inventory", began, fmt.Sprintf("table=%s rows=%d", st.name, n)); err != nil {
			return err
		}
	}
	return nil
}

// ---- Metrics ----

// MetricSpec says which metrics to read for one resource type.
type MetricSpec struct {
	Namespace    string // the resource type as Azure Monitor names it
	Metrics      []string
	Aggregations []string
	// MaxInterval is the longest interval the metrics support, such as PT12H, when it
	// is shorter than a day. A run asking for longer intervals uses this instead.
	MaxInterval string
}

// DefaultMetricSpecs are the utilization metrics read for the resource types that
// usually cost the most. A type may appear more than once, when its metrics need
// different aggregations.
var DefaultMetricSpecs = []MetricSpec{
	{Namespace: "Microsoft.Compute/virtualMachines", Metrics: []string{"Percentage CPU", "Available Memory Bytes"}, Aggregations: []string{"average", "minimum", "maximum"}},
	{Namespace: "Microsoft.Compute/virtualMachineScaleSets", Metrics: []string{"Percentage CPU", "Available Memory Bytes"}, Aggregations: []string{"average", "minimum", "maximum"}},
	{Namespace: "Microsoft.ContainerService/managedClusters", Metrics: []string{"node_cpu_usage_percentage", "node_memory_working_set_percentage"}, Aggregations: []string{"average", "maximum"}, MaxInterval: "PT12H"},
	{Namespace: "Microsoft.Web/serverFarms", Metrics: []string{"CpuPercentage", "MemoryPercentage"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.Sql/servers/databases", Metrics: []string{"cpu_percent", "dtu_consumption_percent", "storage_percent"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.Sql/servers/elasticPools", Metrics: []string{"cpu_percent", "storage_percent"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.DBforPostgreSQL/flexibleServers", Metrics: []string{"cpu_percent", "memory_percent", "storage_percent"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.DBforMySQL/flexibleServers", Metrics: []string{"cpu_percent", "memory_percent", "storage_percent"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.Cache/redis", Metrics: []string{"percentProcessorTime", "usedmemorypercentage", "serverLoad"}, Aggregations: []string{"average", "maximum"}},
	{Namespace: "Microsoft.DocumentDB/databaseAccounts", Metrics: []string{"TotalRequestUnits"}, Aggregations: []string{"total"}},
	{Namespace: "Microsoft.DocumentDB/databaseAccounts", Metrics: []string{"NormalizedRUConsumption"}, Aggregations: []string{"maximum"}},
	{Namespace: "Microsoft.Storage/storageAccounts", Metrics: []string{"UsedCapacity"}, Aggregations: []string{"average"}},
	{Namespace: "Microsoft.Storage/storageAccounts", Metrics: []string{"Transactions"}, Aggregations: []string{"total"}},
}

// intervalFor is the run's interval, or the spec's MaxInterval when that is shorter.
func intervalFor(run string, spec MetricSpec) string {
	if spec.MaxInterval == "" {
		return run
	}
	r, ok1 := isoDuration(run)
	m, ok2 := isoDuration(spec.MaxInterval)
	if ok1 && ok2 && m < r {
		return spec.MaxInterval
	}
	return run
}

// isoDuration reads the ISO 8601 durations Azure Monitor uses: PnD, PTnH and PTnM.
func isoDuration(s string) (time.Duration, bool) {
	s = strings.ToUpper(s)
	var n int
	switch {
	case strings.HasPrefix(s, "PT") && strings.HasSuffix(s, "H"):
		if _, err := fmt.Sscanf(s, "PT%dH", &n); err == nil {
			return time.Duration(n) * time.Hour, true
		}
	case strings.HasPrefix(s, "PT") && strings.HasSuffix(s, "M"):
		if _, err := fmt.Sscanf(s, "PT%dM", &n); err == nil {
			return time.Duration(n) * time.Minute, true
		}
	case strings.HasPrefix(s, "P") && strings.HasSuffix(s, "D"):
		if _, err := fmt.Sscanf(s, "P%dD", &n); err == nil {
			return time.Duration(n) * 24 * time.Hour, true
		}
	}
	return 0, false
}

// MetricsOptions control a metrics run.
type MetricsOptions struct {
	Days     int    // how far back from the start of today; Azure keeps 93 days
	Interval string // P1D or PT1H
	Workers  int
	Specs    []MetricSpec
}

type metricJob struct {
	spec   MetricSpec
	sub    string
	region string
	ids    []string
}

// Metrics reads utilization metrics for the resources in the last inventory and
// replaces those already loaded for the same period. A batch that fails is logged and
// skipped; a metric a resource type does not have is skipped from then on.
func (c *Collector) Metrics(ctx context.Context, o MetricsOptions) error {
	began := time.Now()
	end := time.Now().UTC().Truncate(24 * time.Hour)
	start := end.AddDate(0, 0, -o.Days)

	byType := map[string][]MetricSpec{}
	var types, namespaces []string
	for _, s := range o.Specs {
		t := strings.ToLower(s.Namespace)
		if _, ok := byType[t]; !ok {
			types = append(types, t)
			namespaces = append(namespaces, s.Namespace)
		}
		byType[t] = append(byType[t], s)
	}
	targets, err := c.Store.MetricTargets(ctx, types)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		c.Log.Warn("no resources to read metrics for: run inventory first")
		return nil
	}

	// Group resources sharing a subscription, region and type, 50 to a batch.
	var jobs []metricJob
	for i := 0; i < len(targets); {
		j := i
		for j < len(targets) && j-i < azure.MetricsBatchSize &&
			targets[j].Subscription == targets[i].Subscription &&
			targets[j].Location == targets[i].Location && targets[j].Type == targets[i].Type {
			j++
		}
		ids := make([]string, 0, j-i)
		for _, t := range targets[i:j] {
			ids = append(ids, t.ID)
		}
		for _, spec := range byType[targets[i].Type] {
			jobs = append(jobs, metricJob{spec: spec, sub: targets[i].Subscription, region: targets[i].Location, ids: ids})
		}
		i = j
	}
	c.Log.Info("reading metrics", "resources", len(targets), "batches", len(jobs), "from", start.Format(time.DateOnly), "to", end.Format(time.DateOnly))

	w, err := c.Store.CreateRaw("metrics/metrics.ndjson")
	if err != nil {
		return err
	}
	var (
		mu       sync.Mutex
		writeErr error
		failed   int
		bad      sync.Map // namespace|metric the type does not have
		next     = make(chan metricJob)
		wg       sync.WaitGroup
	)
	// write saves points to the file. The workers share it, so it takes a lock first.
	write := func(points []azure.MetricPoint) {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range points {
			if writeErr == nil {
				writeErr = w.Write(p)
			}
		}
	}
	for range max(o.Workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range next {
				if err := c.metricJob(ctx, job, start, end, o.Interval, &bad, write); err != nil {
					c.Log.Warn("metrics batch failed", "type", job.spec.Namespace, "subscription", job.sub,
						"region", job.region, "resources", len(job.ids), "err", err)
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}
		}()
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		next <- job
	}
	close(next)
	wg.Wait()
	if err := w.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := c.Store.ReplaceMetrics(ctx, w, namespaces, start, end)
	if err != nil {
		return err
	}
	c.Log.Info("metrics loaded", "rows", n, "failed_batches", failed, "took", time.Since(began).Round(time.Second))
	return c.Store.LogLoad(ctx, "metrics", began,
		fmt.Sprintf("days=%d interval=%s resources=%d batches=%d failed=%d rows=%d", o.Days, o.Interval, len(targets), len(jobs), failed, n))
}

// metricJob reads the metrics for one batch of resources and passes them to write. If
// Azure rejects the batch, it asks for each metric alone and remembers in bad the ones
// that do not exist, so they are not asked for again.
func (c *Collector) metricJob(ctx context.Context, job metricJob, start, end time.Time, interval string,
	bad *sync.Map, write func([]azure.MetricPoint)) error {
	var metrics []string
	for _, m := range job.spec.Metrics {
		if _, skip := bad.Load(strings.ToLower(job.spec.Namespace) + "|" + m); !skip {
			metrics = append(metrics, m)
		}
	}
	// query asks Azure for the given metrics for this batch.
	query := func(metrics []string) ([]azure.MetricPoint, error) {
		return c.Azure.MetricsBatch(ctx, azure.MetricsQuery{
			Subscription: job.sub, Region: job.region, Namespace: job.spec.Namespace,
			Metrics: metrics, Aggregations: job.spec.Aggregations, Interval: intervalFor(interval, job.spec),
			Start: start, End: end, ResourceIDs: job.ids,
		})
	}
	if len(metrics) == 0 {
		return nil
	}
	points, err := query(metrics)
	if err == nil {
		write(points)
		return nil
	}
	if !azure.IsStatus(err, http.StatusBadRequest) {
		return err
	}
	// A bad request usually means one metric does not exist for this type (such as
	// dtu_consumption_percent on a vCore database). Try each on its own.
	for _, m := range metrics {
		points, err := query([]string{m})
		if azure.IsStatus(err, http.StatusBadRequest) {
			if _, loaded := bad.LoadOrStore(strings.ToLower(job.spec.Namespace)+"|"+m, true); !loaded {
				c.Log.Warn("skipping metric", "type", job.spec.Namespace, "metric", m, "err", err)
			}
			continue
		}
		if err != nil {
			return err
		}
		write(points)
	}
	return nil
}

// ParseSpecs reads metric specs from a JSON file, to replace the defaults.
func ParseSpecs(path string) ([]MetricSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Namespace    string   `json:"namespace"`
		Metrics      []string `json:"metrics"`
		Aggregations []string `json:"aggregations"`
		MaxInterval  string   `json:"maxInterval"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	specs := make([]MetricSpec, len(raw))
	for i, r := range raw {
		specs[i] = MetricSpec{Namespace: r.Namespace, Metrics: r.Metrics, Aggregations: r.Aggregations, MaxInterval: r.MaxInterval}
	}
	return specs, nil
}
