// Command azcost loads Azure costs, inventory, Advisor recommendations and utilization
// metrics into a DuckDB file for analysis. It only reads from Azure.
package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"azure-cost-export/internal/azure"
	"azure-cost-export/internal/collect"
	"azure-cost-export/internal/server"
	"azure-cost-export/internal/store"
)

const usage = `azcost loads Azure costs, inventory and metrics into a DuckDB file.

Usage: azcost <command> [flags]

Commands:
  all           inventory, then costs, then metrics: the usual scheduled run
  costs         download cost details reports, month by month
  inventory     snapshot every resource, subscription and Advisor recommendation
  metrics       read utilization metrics for the inventoried resources
  import-costs  load cost files you already have, such as a scheduled export
  rebuild       rebuild the costs table and the views from the files kept
  sql           run a query and print the result
  serve         run the local API for the desktop app

Run "azcost <command> -h" for a command's flags. Signs in the way the Azure CLI and
SDKs do: az login, a managed identity, or AZURE_CLIENT_ID / AZURE_TENANT_ID /
AZURE_CLIENT_SECRET for a service principal.
`

// main is where the program starts. It reads the command name (such as "costs"), runs the
// matching function, and exits with code 1 if that fails or 2 if it was typed wrong. ctx
// is cancelled on Ctrl+C, which tells the running work to stop.
func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "all":
		err = runAll(ctx, args)
	case "costs":
		err = runCosts(ctx, args)
	case "inventory":
		err = runInventory(ctx, args)
	case "metrics":
		err = runMetrics(ctx, args)
	case "import-costs":
		err = runImportCosts(ctx, args)
	case "rebuild":
		err = runRebuild(ctx, args)
	case "sql":
		err = runSQL(ctx, args)
	case "serve":
		err = runServe(ctx, args)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "azcost:", err)
		os.Exit(1)
	}
}

// common holds the flags every command has.
type common struct {
	db, data string
	verbose  bool
	log      *slog.Logger
}

// register adds the flags every command but serve has: -db, -data and -v. The (c *common) before the
// name makes this a method: a function that belongs to a common value, called as
// cm.register(...).
func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.db, "db", envOr("AZCOST_DB", "azcost.duckdb"), "DuckDB file (env AZCOST_DB)")
	fs.StringVar(&c.data, "data", envOr("AZCOST_DATA", "data"), "folder for downloaded files (env AZCOST_DATA)")
	fs.BoolVar(&c.verbose, "v", false, "log every request")
}

// open sets up logging, then opens the database. The caller must close it, which is why
// the commands below say "defer st.Close()": defer runs a call when the function ends.
func (c *common) open(ctx context.Context) (*store.Store, error) {
	level := slog.LevelInfo
	if c.verbose {
		level = slog.LevelDebug
	}
	c.log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	return store.Open(ctx, c.db, c.data)
}

// collector signs in to Azure and returns the object that downloads data into the
// database.
func (c *common) collector(st *store.Store) (*collect.Collector, error) {
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("sign in: %w", err)
	}
	return &collect.Collector{Azure: azure.NewClient(cred, c.log), Store: st, Log: c.log}, nil
}

// envOr returns an environment variable's value, or def when it is not set.
func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// splitList splits "a, b,c" into a list, dropping spaces and empty items.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---- flag groups ----

type costFlags struct {
	scope, from, to, metric string
}

// register adds the flags for choosing which costs to download.
func (f *costFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.scope, "scope", os.Getenv("AZCOST_SCOPE"),
		"billing scope, such as /providers/Microsoft.Billing/billingAccounts/1234567 (env AZCOST_SCOPE)")
	fs.StringVar(&f.from, "from", "", "first month, YYYY-MM (default: last month)")
	fs.StringVar(&f.to, "to", "", "last month, YYYY-MM (default: this month)")
	fs.StringVar(&f.metric, "metric", "ActualCost", "ActualCost, AmortizedCost, or both separated by a comma")
}

// run checks the cost flags, works out which months to read (last month and this month
// unless told otherwise), and downloads them.
func (f *costFlags) run(ctx context.Context, c *collect.Collector) error {
	if f.scope == "" {
		return errors.New("-scope is required: a billing account, billing profile, management group or subscription")
	}
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	first, last := thisMonth.AddDate(0, -1, 0), thisMonth
	var err error
	if f.from != "" {
		if first, err = collect.ParseMonth(f.from); err != nil {
			return err
		}
	}
	if f.to != "" {
		if last, err = collect.ParseMonth(f.to); err != nil {
			return err
		}
	}
	if last.Before(first) {
		return fmt.Errorf("-to %s is before -from %s", last.Format("2006-01"), first.Format("2006-01"))
	}
	for _, m := range splitList(f.metric) {
		if err := c.Costs(ctx, f.scope, m, first, last); err != nil {
			return err
		}
	}
	return nil
}

type graphFlags struct{ subs, mgs string }

// register adds the flags for choosing which subscriptions to inventory.
func (f *graphFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.subs, "subscriptions", "", "subscription ids, comma separated (default: every one you can read)")
	fs.StringVar(&f.mgs, "management-groups", "", "management group ids, comma separated")
}

// scope turns the flags' text into the lists the Azure client needs.
func (f *graphFlags) scope() azure.GraphScope {
	return azure.GraphScope{Subscriptions: splitList(f.subs), ManagementGroups: splitList(f.mgs)}
}

type metricFlags struct {
	days, workers int
	interval      string
	specs         string
}

// register adds the flags for choosing which usage metrics to read.
func (f *metricFlags) register(fs *flag.FlagSet) {
	fs.IntVar(&f.days, "days", 30, "days of metrics to read, up to 93")
	fs.StringVar(&f.interval, "interval", "P1D", "P1D for daily values, PT1H for hourly")
	fs.IntVar(&f.workers, "workers", 8, "requests to run at once")
	fs.StringVar(&f.specs, "metric-specs", "", "JSON file listing the metrics to read, replacing the defaults")
}

// options checks the metric flags and turns them into settings for a metrics run.
func (f *metricFlags) options() (collect.MetricsOptions, error) {
	if f.days < 1 || f.days > 93 {
		return collect.MetricsOptions{}, fmt.Errorf("-days %d: Azure keeps 93 days of metrics", f.days)
	}
	specs := collect.DefaultMetricSpecs
	if f.specs != "" {
		var err error
		if specs, err = collect.ParseSpecs(f.specs); err != nil {
			return collect.MetricsOptions{}, err
		}
	}
	return collect.MetricsOptions{Days: f.days, Interval: f.interval, Workers: f.workers, Specs: specs}, nil
}

// ---- commands ----

// runAll is "azcost all": inventory, then costs, then metrics. It stops at the first step
// that fails. Go has no exceptions: a function returns an error as its last value, and "if
// err != nil" checks for it.
func runAll(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("all", flag.ContinueOnError)
	var (
		cm  common
		cf  costFlags
		gf  graphFlags
		mf  metricFlags
		skp string
	)
	cm.register(fs)
	cf.register(fs)
	gf.register(fs)
	mf.register(fs)
	fs.StringVar(&skp, "skip", "", "steps to skip: inventory, costs, metrics")
	if err := fs.Parse(args); err != nil {
		return err
	}
	skip := map[string]bool{}
	for _, s := range splitList(skp) {
		skip[s] = true
	}
	opts, err := mf.options()
	if err != nil {
		return err
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := cm.collector(st)
	if err != nil {
		return err
	}
	if !skip["inventory"] {
		if err := c.Inventory(ctx, gf.scope()); err != nil {
			return fmt.Errorf("inventory: %w", err)
		}
	}
	if !skip["costs"] {
		if err := cf.run(ctx, c); err != nil {
			return fmt.Errorf("costs: %w", err)
		}
	}
	if !skip["metrics"] {
		if err := c.Metrics(ctx, opts); err != nil {
			return fmt.Errorf("metrics: %w", err)
		}
	}
	return nil
}

// runCosts is "azcost costs": download costs only.
func runCosts(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("costs", flag.ContinueOnError)
	var cm common
	var cf costFlags
	cm.register(fs)
	cf.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := cm.collector(st)
	if err != nil {
		return err
	}
	return cf.run(ctx, c)
}

// runInventory is "azcost inventory": list resources, subscriptions and Advisor
// recommendations only.
func runInventory(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("inventory", flag.ContinueOnError)
	var cm common
	var gf graphFlags
	cm.register(fs)
	gf.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := cm.collector(st)
	if err != nil {
		return err
	}
	return c.Inventory(ctx, gf.scope())
}

// runMetrics is "azcost metrics": read usage metrics only, for resources already
// inventoried.
func runMetrics(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("metrics", flag.ContinueOnError)
	var cm common
	var mf metricFlags
	cm.register(fs)
	mf.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts, err := mf.options()
	if err != nil {
		return err
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	c, err := cm.collector(st)
	if err != nil {
		return err
	}
	return c.Metrics(ctx, opts)
}

// runImportCosts is "azcost import-costs": load cost files already on this computer. It
// does not contact Azure.
func runImportCosts(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("import-costs", flag.ContinueOnError)
	var cm common
	var metric, period string
	cm.register(fs)
	fs.StringVar(&metric, "metric", "ActualCost", "ActualCost or AmortizedCost: what the files hold")
	fs.StringVar(&period, "period", "", "the month the files cover, YYYY-MM (required)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: azcost import-costs -period YYYY-MM [flags] file.csv|file.csv.gz|file.parquet ...")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if period == "" || fs.NArg() == 0 {
		fs.Usage()
		return flag.ErrHelp
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	began := time.Now()
	rows, err := st.ImportCostFiles(ctx, "import", metric, period, fs.Args())
	if err != nil {
		return err
	}
	n, err := st.RebuildCosts(ctx)
	if err != nil {
		return err
	}
	cm.log.Info("imported", "metric", metric, "period", period, "rows", rows, "costs_rows", n)
	return st.LogLoad(ctx, "import-costs", began, fmt.Sprintf("metric=%s period=%s files=%d rows=%d", metric, period, fs.NArg(), rows))
}

// runRebuild is "azcost rebuild": build the costs table again from the files kept on disk.
// It does not contact Azure.
func runRebuild(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rebuild", flag.ContinueOnError)
	var cm common
	cm.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	n, err := st.RebuildCosts(ctx)
	if err != nil {
		return err
	}
	cm.log.Info("costs table rebuilt", "rows", n)
	return nil
}

// runSQL is "azcost sql": run a query on the local database and print the result as a
// table or CSV. The query can change the local database, but never Azure.
func runSQL(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sql", flag.ContinueOnError)
	var cm common
	var file string
	var asCSV bool
	cm.register(fs)
	fs.StringVar(&file, "f", "", "read the query from a file")
	fs.BoolVar(&asCSV, "csv", false, "print CSV instead of a table")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `Usage: azcost sql [flags] "SELECT ..."   or   azcost sql -f query.sql`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.Join(fs.Args(), " ")
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		query = string(b)
	}
	if strings.TrimSpace(query) == "" {
		fs.Usage()
		return flag.ErrHelp
	}
	st, err := cm.open(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := st.DB().QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var out interface {
		Write([]string) error
	}
	var flush func() error
	if asCSV {
		w := csv.NewWriter(os.Stdout)
		out, flush = w, func() error { w.Flush(); return w.Error() }
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		out = tabRow{tw}
		flush = tw.Flush
	}
	if err := out.Write(cols); err != nil {
		return err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		rec := make([]string, len(vals))
		for i, v := range vals {
			rec[i] = format(v, !asCSV)
		}
		if err := out.Write(rec); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

type tabRow struct{ w *tabwriter.Writer }

// Write prints one row with tabs between its values, which tabwriter lines up in columns.
func (t tabRow) Write(rec []string) error {
	_, err := fmt.Fprintln(t.w, strings.Join(rec, "\t"))
	return err
}

// format turns a database value into text. short rounds numbers and cuts long text, to fit
// a table on screen.
func format(v any, short bool) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		if short && math.Abs(x) >= 0.01 {
			return strconv.FormatFloat(x, 'f', 2, 64)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 {
			return x.Format(time.DateOnly)
		}
		return x.Format(time.RFC3339)
	case []byte:
		return string(x)
	case string:
		if short && len(x) > 80 {
			return x[:77] + "..."
		}
		return x
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		s := string(b)
		if short && len(s) > 80 {
			s = s[:77] + "..."
		}
		return s
	}
	return fmt.Sprint(v)
}

// runServe is "azcost serve": run the local server the desktop app talks to. It prints its
// port and secret token for the app to read, then runs until it is told to stop.
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var (
		workdir    string
		port       int
		watchStdin bool
	)
	fs.StringVar(&workdir, "workdir", "", "folder for the database, downloads and settings (required)")
	fs.IntVar(&port, "port", 0, "port on 127.0.0.1 (0 picks a free one)")
	fs.BoolVar(&watchStdin, "watch-stdin", false, "exit when standard input closes, as when the app that started this quits")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if workdir == "" {
		return errors.New("-workdir is required")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watchStdin {
		go func() {
			io.Copy(io.Discard, os.Stdin)
			cancel()
		}()
	}
	srv, err := server.New(ctx, workdir, log)
	if err != nil {
		return err
	}
	defer srv.Close()
	srv.Resume(ctx)
	return srv.Serve(ctx, port, func(addr *net.TCPAddr) {
		// The one line on standard output: how the app reaches the API.
		json.NewEncoder(os.Stdout).Encode(map[string]any{"port": addr.Port, "token": srv.Token()})
	})
}
