package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"azure-cost-export/internal/azure"
)

// fakeCred hands out a token shaped like Entra ID's, so Whoami can read it.
type fakeCred struct{}

// GetToken returns a made-up token for the requested directory.
func (fakeCred) GetToken(_ context.Context, o policy.TokenRequestOptions) (azcore.AccessToken, error) {
	tid := o.TenantID
	if tid == "" {
		tid = "home"
	}
	claims, _ := json.Marshal(map[string]string{"name": "Test User", "upn": "test@example.com", "tid": tid})
	tok := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	return azcore.AccessToken{Token: tok, ExpiresOn: time.Now().Add(time.Hour)}, nil
}

const (
	vmID   = "/subscriptions/s1/resourceGroups/RG/providers/Microsoft.Compute/virtualMachines/vm1"
	diskID = "/subscriptions/s1/resourceGroups/RG/providers/Microsoft.Compute/disks/olddisk"
)

// fakeAzure starts a local server that answers like Azure, with one VM and one unused
// disk.
func fakeAzure(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	var srv *httptest.Server
	// day is midnight n days ago.
	day := func(n int) time.Time { return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -n) }
	// list makes a handler that answers with v, wrapped the way Azure wraps lists.
	list := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(map[string]any{"value": v}) }
	}
	mux.HandleFunc("GET /tenants", list([]any{map[string]any{"tenantId": "t1", "displayName": "Contoso"}}))
	mux.HandleFunc("GET /subscriptions", list([]any{
		map[string]any{"subscriptionId": "s1", "displayName": "Prod", "state": "Enabled", "tenantId": "t1"},
		map[string]any{"subscriptionId": "s9", "displayName": "Elsewhere", "state": "Enabled", "tenantId": "other"},
	}))
	mux.HandleFunc("GET /providers/Microsoft.Billing/billingAccounts", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":"AuthorizationFailed"}}`, http.StatusForbidden)
	})
	mux.HandleFunc("POST /providers/Microsoft.ResourceGraph/resources", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query         string
			Subscriptions []string
		}
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.Subscriptions) != 1 || body.Subscriptions[0] != "s1" {
			t.Errorf("graph scope = %v, want the chosen subscription", body.Subscriptions)
		}
		var data []any
		switch {
		case strings.HasPrefix(body.Query, "resourcecontainers"):
			data = []any{map[string]any{"id": "/subscriptions/s1", "name": "Prod", "type": "microsoft.resources/subscriptions", "subscriptionId": "s1"}}
		case strings.HasPrefix(body.Query, "resources"):
			data = []any{
				map[string]any{"id": vmID, "name": "vm1", "type": "microsoft.compute/virtualmachines", "location": "eastus", "resourceGroup": "RG", "subscriptionId": "s1", "properties": map[string]any{}},
				map[string]any{"id": diskID, "name": "olddisk", "type": "microsoft.compute/disks", "location": "eastus", "resourceGroup": "RG", "subscriptionId": "s1", "properties": map[string]any{"diskState": "Unattached"}},
			}
		case strings.HasPrefix(body.Query, "advisorresources"):
			data = []any{map[string]any{"id": "/subscriptions/s1/providers/Microsoft.Advisor/recommendations/sp", "name": "sp", "subscriptionId": "s1",
				"properties": map[string]any{"category": "Cost", "impact": "High",
					"shortDescription":   map[string]any{"problem": "Consider purchasing a savings plan", "solution": "Buy one"},
					"extendedProperties": map[string]any{"term": "P3Y", "annualSavingsAmount": "1200", "savingsCurrency": "USD", "recommendationSubCategory": "SavingsPlan", "commitment": "0.5"}}}}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	mux.HandleFunc("POST /subscriptions/s1/providers/Microsoft.CostManagement/generateCostDetailsReport", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", srv.URL+"/op")
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /op", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"Completed","manifest":{"blobs":[{"blobLink":"` + srv.URL + `/blob.csv?sig=x"}]}}`))
	})
	mux.HandleFunc("GET /blob.csv", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("date,subscriptionId,subscriptionName,ResourceId,meterCategory,meterName,costInBillingCurrency,paygCostInBillingCurrency,billingCurrency,chargeType,pricingModel\n")
		for d := 1; d <= 10; d++ {
			fmt.Fprintf(&b, "%s,s1,Prod,%s,Virtual Machines,D4s v5,10,10,USD,Usage,OnDemand\n", day(d).Format(time.DateOnly), vmID)
			fmt.Fprintf(&b, "%s,s1,Prod,%s,Storage,P10 LRS Disk,1,1,USD,Usage,OnDemand\n", day(d).Format(time.DateOnly), diskID)
		}
		io.WriteString(w, b.String())
	})
	mux.HandleFunc("POST /eastus/subscriptions/{sub}/metrics:getBatch", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ ResourceIDs []string }
		json.NewDecoder(r.Body).Decode(&body)
		var points []any
		for d := 1; d <= 10; d++ {
			points = append(points, map[string]any{"timeStamp": day(d).Format(time.RFC3339), "average": 4.0, "maximum": 12.0})
		}
		var values []any
		for _, id := range body.ResourceIDs {
			var metrics []any
			for _, n := range strings.Split(r.URL.Query().Get("metricnames"), ",") {
				metrics = append(metrics, map[string]any{"name": map[string]any{"value": n}, "unit": "Percent",
					"timeseries": []any{map[string]any{"data": points}}})
			}
			values = append(values, map[string]any{"resourceid": id, "value": metrics})
		}
		json.NewEncoder(w).Encode(map[string]any{"values": values})
	})
	srv = httptest.NewServer(mux)
	return srv
}

type apiClient struct {
	t     *testing.T
	h     http.Handler
	token string
}

// call sends a request the way the app does, decodes the answer into out, and returns the
// status code.
func (a apiClient) call(method, path string, body any, out any) int {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Token", a.token)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			a.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
	}
	return rec.Code
}

// Goes through the whole app against a fake Azure: sign in, choose a directory and
// subscriptions, load, read every report, and restart.
func TestDesktopFlow(t *testing.T) {
	az := fakeAzure(t)
	defer az.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(context.Background(), t.TempDir(), log)
	if err != nil {
		t.Fatal(err)
	}
	s.newCredential = func(string) (azcore.TokenCredential, error) { return fakeCred{}, nil }
	s.newClient = func(cred azcore.TokenCredential, log *slog.Logger) *azure.Client {
		c := azure.NewClient(cred, log)
		c.ARMEndpoint = az.URL
		c.MetricsEndpoint = func(region string) string { return az.URL + "/" + region }
		c.Sleep = func(context.Context, time.Duration) error { return nil }
		return c
	}
	api := apiClient{t: t, h: s.Handler(), token: s.Token()}

	if code := (apiClient{t: t, h: s.Handler(), token: "wrong"}).call("GET", "/api/state", nil, nil); code != http.StatusForbidden {
		t.Fatalf("a wrong token got %d, want 403", code)
	}

	var acct azure.Account
	if code := api.call("POST", "/api/signin", map[string]string{"method": "cli"}, &acct); code != 200 || acct.Username != "test@example.com" {
		t.Fatalf("sign in: %d %+v", code, acct)
	}
	var tenants []azure.Tenant
	api.call("GET", "/api/tenants", nil, &tenants)
	if len(tenants) != 1 || tenants[0].DisplayName != "Contoso" {
		t.Fatalf("tenants = %+v", tenants)
	}
	if code := api.call("POST", "/api/tenant", map[string]string{"tenantId": "t1", "name": "Contoso"}, &acct); code != 200 || acct.TenantID != "t1" {
		t.Fatalf("choose tenant: %d %+v", code, acct)
	}
	var subs []azure.Subscription
	api.call("GET", "/api/subscriptions", nil, &subs)
	if len(subs) != 1 || subs[0].ID != "s1" {
		t.Fatalf("subscriptions = %+v, want only the chosen directory's", subs)
	}
	var billing []azure.BillingAccount
	if code := api.call("GET", "/api/billing-accounts", nil, &billing); code != 200 || len(billing) != 0 {
		t.Fatalf("billing accounts: %d %+v; no access should be an empty list", code, billing)
	}

	var errResp map[string]string
	if code := api.call("POST", "/api/config", map[string]any{"subscriptions": []SubRef{}, "costSource": "subscriptions", "months": 1, "metricDays": 30}, &errResp); code != 400 {
		t.Fatalf("empty selection: %d %v", code, errResp)
	}
	var cfg Config
	if code := api.call("POST", "/api/config", map[string]any{
		"subscriptions": []SubRef{{ID: "s1", Name: "Prod"}}, "costSource": "subscriptions", "months": 1, "metricDays": 30,
	}, &cfg); code != 200 {
		t.Fatalf("config: %d", code)
	}

	var st syncStatus
	if code := api.call("POST", "/api/sync", nil, &st); code != 200 || !st.Running {
		t.Fatalf("start sync: %d %+v", code, st)
	}
	deadline := time.Now().Add(30 * time.Second)
	for st.Running && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		api.call("GET", "/api/sync", nil, &st)
	}
	if st.Running || st.Error != "" || st.Phase != "done" {
		t.Fatalf("sync ended: %+v", st)
	}

	// report runs a named report and returns its tables.
	report := func(name string) map[string]struct {
		Columns []string
		Rows    [][]any
	} {
		var out map[string]struct {
			Columns []string
			Rows    [][]any
		}
		if code := api.call("POST", "/api/report", map[string]any{"name": name}, &out); code != 200 {
			t.Fatalf("report %s: %d", name, code)
		}
		return out
	}
	// col finds a column's position by name.
	col := func(cols []string, name string) int {
		for i, c := range cols {
			if c == name {
				return i
			}
		}
		t.Fatalf("no column %s in %v", name, cols)
		return -1
	}

	ov := report("overview")
	k := ov["kpis"]
	if got := k.Rows[0][col(k.Columns, "cost_30d")]; got != 110.0 {
		t.Errorf("cost_30d = %v, want 110", got)
	}
	sav := ov["savings"]
	byCat := map[string]float64{}
	for _, r := range sav.Rows {
		byCat[r[0].(string)] = r[col(sav.Columns, "monthly")].(float64)
	}
	if byCat["Idle and orphaned resources"] != 10 || byCat["Rightsizing"] != 50 || byCat["Reservations and savings plans"] != 100 {
		t.Errorf("savings = %v; want idle 10 (the disk), rightsizing 50 (half the VM), commitments 100 (1200 a year)", byCat)
	}

	rs := report("rightsizing")["rows"]
	if len(rs.Rows) != 1 || rs.Rows[0][0] != "vm1" || rs.Rows[0][col(rs.Columns, "confidence")] != "High" {
		t.Errorf("rightsizing = %v", rs.Rows)
	}
	idle := report("idle")["rows"]
	if len(idle.Rows) != 1 || idle.Rows[0][col(idle.Columns, "name")] != "olddisk" {
		t.Errorf("idle = %v", idle.Rows)
	}
	cm := report("commitments")
	if len(cm["recommendations"].Rows) != 1 || len(cm["always_on"].Rows) != 1 {
		t.Errorf("commitments: %d recommendations, %d always-on; want 1 and 1 (the VM)", len(cm["recommendations"].Rows), len(cm["always_on"].Rows))
	}
	if adv := report("advisor")["rows"]; len(adv.Rows) != 1 {
		t.Errorf("advisor = %v", adv.Rows)
	}

	// Settings and data survive a restart.
	s.Close()
	s2, err := New(context.Background(), s.workdir, log)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.cfg.TenantID != "t1" || len(s2.cfg.Subscriptions) != 1 || s2.cfg.LastSync.IsZero() || s2.cfg.AuthMethod != "cli" {
		t.Errorf("reloaded config = %+v", s2.cfg)
	}
	var n int
	s2.Store().DB().QueryRow("SELECT count(*) FROM selected_subscriptions").Scan(&n)
	if n != 1 {
		t.Errorf("selected subscriptions after restart = %d, want 1", n)
	}
}
