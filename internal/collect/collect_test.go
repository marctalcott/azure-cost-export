package collect

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"azure-cost-export/internal/azure"
	"azure-cost-export/internal/store"
)

type fakeCred struct{}

// GetToken returns a made-up token, so tests need no real sign-in.
func (fakeCred) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "t", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

const vmID = "/subscriptions/S1/resourceGroups/RG/providers/Microsoft.Compute/virtualMachines/vm1"
const dbID = "/subscriptions/S1/resourceGroups/RG/providers/Microsoft.Sql/servers/srv/databases/db1"

// fakeAzure answers like Resource Graph, Cost Management, blob storage and Azure Monitor.
func fakeAzure(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var badMetricCalls atomic.Int32
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("POST /providers/Microsoft.ResourceGraph/resources", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		json.NewDecoder(r.Body).Decode(&body)
		var data []any
		switch {
		case strings.HasPrefix(body.Query, "resourcecontainers"):
			data = []any{map[string]any{"id": "/subscriptions/S1", "name": "Prod", "type": "microsoft.resources/subscriptions", "subscriptionId": "S1"}}
		case strings.HasPrefix(body.Query, "resources"):
			data = []any{
				map[string]any{"id": vmID, "name": "vm1", "type": "microsoft.compute/virtualmachines", "location": "eastus", "resourceGroup": "RG", "subscriptionId": "S1"},
				map[string]any{"id": dbID, "name": "db1", "type": "microsoft.sql/servers/databases", "location": "eastus", "resourceGroup": "RG", "subscriptionId": "S1"},
			}
		case strings.HasPrefix(body.Query, "advisorresources"):
			data = []any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	mux.HandleFunc("POST /providers/Microsoft.Billing/billingAccounts/1/providers/Microsoft.CostManagement/generateCostDetailsReport",
		func(w http.ResponseWriter, r *http.Request) {
			var body struct{ TimePeriod struct{ Start string } }
			json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Location", srv.URL+"/op/"+body.TimePeriod.Start)
			w.WriteHeader(http.StatusAccepted)
		})
	mux.HandleFunc("GET /op/{start}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("start") == "2026-10-01" {
			w.Write([]byte(`{"status":"NoDataFound"}`))
			return
		}
		w.Write([]byte(`{"status":"Completed","manifest":{"blobs":[{"blobLink":"` + srv.URL + `/blob/part1.csv?sv=x&sig=y"}]}}`))
	})
	mux.HandleFunc("GET /blob/part1.csv", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a pre-signed blob link must be fetched without a token")
		}
		io.WriteString(w, "Date,SubscriptionId,ResourceId,CostInBillingCurrency,BillingCurrency\n"+
			"11/05/2026,S1,"+vmID+",30.40,USD\n11/06/2026,S1,"+dbID+",14.52,USD\n")
	})
	mux.HandleFunc("POST /eastus/subscriptions/{sub}/metrics:getBatch", func(w http.ResponseWriter, r *http.Request) {
		names := r.URL.Query().Get("metricnames")
		ns := r.URL.Query().Get("metricnamespace")
		var body struct{ ResourceIDs []string }
		json.NewDecoder(r.Body).Decode(&body)
		// The database has no DTU metric: asking for it fails the whole batch.
		if strings.Contains(names, "dtu_consumption_percent") {
			badMetricCalls.Add(1)
			http.Error(w, `{"code":"BadRequest","message":"Failed to find metric configuration"}`, http.StatusBadRequest)
			return
		}
		var values []any
		for _, id := range body.ResourceIDs {
			var metrics []any
			for _, n := range strings.Split(names, ",") {
				metrics = append(metrics, map[string]any{
					"name": map[string]any{"value": n}, "unit": "Percent", "errorCode": "Success",
					"timeseries": []any{map[string]any{"data": []any{map[string]any{
						"timeStamp": time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1).Format(time.RFC3339),
						"average":   12.5, "maximum": 80}}}},
				})
			}
			values = append(values, map[string]any{"resourceid": id, "namespace": ns, "value": metrics})
		}
		json.NewEncoder(w).Encode(map[string]any{"values": values})
	})
	srv = httptest.NewServer(mux)
	return srv, &badMetricCalls
}

// Runs inventory, costs and metrics against a fake Azure and checks what reaches the
// database.
func TestCollectEndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, badCalls := fakeAzure(t)
	defer srv.Close()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "a.duckdb"), filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	az := azure.NewClient(fakeCred{}, log)
	az.ARMEndpoint = srv.URL
	az.MetricsEndpoint = func(region string) string { return srv.URL + "/" + region }
	az.Sleep = func(context.Context, time.Duration) error { return nil }
	c := &Collector{Azure: az, Store: st, Log: log}

	if err := c.Inventory(ctx, azure.GraphScope{}); err != nil {
		t.Fatal(err)
	}
	first, _ := ParseMonth("2026-10")
	last, _ := ParseMonth("2026-11")
	if err := c.Costs(ctx, "/providers/Microsoft.Billing/billingAccounts/1", "ActualCost", first, last); err != nil {
		t.Fatal(err)
	}
	if err := c.Metrics(ctx, MetricsOptions{Days: 7, Interval: "P1D", Workers: 2, Specs: DefaultMetricSpecs}); err != nil {
		t.Fatal(err)
	}

	var name, sub string
	var cost float64
	err = st.DB().QueryRowContext(ctx, `SELECT name, subscription_name, cost_30d FROM resource_overview ORDER BY cost_30d DESC LIMIT 1`).
		Scan(&name, &sub, &cost)
	if err != nil || name != "vm1" || sub != "Prod" || cost != 30.40 {
		t.Errorf("resource_overview top = %s %s %v, %v; want vm1 Prod 30.40", name, sub, cost, err)
	}

	got := map[string]float64{}
	rows, err := st.DB().QueryContext(ctx, `SELECT name || ' ' || metric, peak FROM metrics_summary`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v float64
		rows.Scan(&k, &v)
		got[k] = v
	}
	for _, k := range []string{"vm1 Percentage CPU", "vm1 Available Memory Bytes", "db1 cpu_percent", "db1 storage_percent"} {
		if got[k] != 80 {
			t.Errorf("metrics_summary[%s] = %v, want 80 (have %v)", k, got[k], got)
		}
	}
	if _, ok := got["db1 dtu_consumption_percent"]; ok {
		t.Error("dtu_consumption_percent should have been skipped")
	}
	// Asked once with all three metrics, then once on its own.
	if n := badCalls.Load(); n != 2 {
		t.Errorf("calls naming the bad metric = %d, want 2", n)
	}

	var loads int
	st.DB().QueryRowContext(ctx, "SELECT count(*) FROM load_log").Scan(&loads)
	if loads != 6 { // 3 inventory tables, 2 cost months, 1 metrics run
		t.Errorf("load_log rows = %d, want 6", loads)
	}
}

// Checks that a download link gives the right file extension.
func TestBlobExt(t *testing.T) {
	for in, want := range map[string]string{
		"https://x/a/part_1.csv?sig=1":    ".csv",
		"https://x/a/part_1.csv.gz?sig=1": ".csv.gz",
		"https://x/a/p.parquet":           ".parquet",
		"https://x/a/p.gz":                ".csv.gz",
		"https://x/a/p":                   ".csv",
	} {
		if got := blobExt(in); got != want {
			t.Errorf("blobExt(%s) = %s, want %s", in, got, want)
		}
	}
}

// Checks that a metric's own longest interval is used when it is shorter than the run's.
func TestIntervalFor(t *testing.T) {
	aks := MetricSpec{MaxInterval: "PT12H"}
	for _, tc := range []struct {
		run  string
		spec MetricSpec
		want string
	}{
		{"P1D", MetricSpec{}, "P1D"},
		{"P1D", aks, "PT12H"},
		{"PT1H", aks, "PT1H"},
		{"PT5M", aks, "PT5M"},
	} {
		if got := intervalFor(tc.run, tc.spec); got != tc.want {
			t.Errorf("intervalFor(%s, %s) = %s, want %s", tc.run, tc.spec.MaxInterval, got, tc.want)
		}
	}
}
