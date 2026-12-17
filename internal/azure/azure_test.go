package azure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

type fakeCred struct{ calls atomic.Int32 }

// GetToken returns a made-up token and counts the calls, so tests need no real sign-in.
func (f *fakeCred) GetToken(_ context.Context, o policy.TokenRequestOptions) (azcore.AccessToken, error) {
	f.calls.Add(1)
	return azcore.AccessToken{Token: "tok-" + o.Scopes[0], ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// testClient points a client at srv and records the waits it would have slept.
func testClient(t *testing.T, srv *httptest.Server) (*Client, *[]time.Duration) {
	t.Helper()
	c := NewClient(&fakeCred{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.ARMEndpoint = srv.URL
	c.MetricsEndpoint = func(region string) string { return srv.URL + "/" + region }
	var waits []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	return c, &waits
}

// Checks that a query reads every page, and waits as long as Azure asks when told to slow
// down. Go runs every function named Test... when you type "go test ./...".
func TestGraphPagesAndRetriesThrottling(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer tok-"+ARMScope {
			t.Errorf("Authorization = %q", got)
		}
		var body struct {
			Query         string   `json:"query"`
			Subscriptions []string `json:"subscriptions"`
			Options       map[string]any
		}
		json.NewDecoder(r.Body).Decode(&body)
		if n == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		switch body.Options["$skipToken"] {
		case nil:
			w.Header().Set("x-ms-user-quota-remaining", "0")
			w.Header().Set("x-ms-user-quota-resets-after", "00:00:04")
			json.NewEncoder(w).Encode(map[string]any{"totalRecords": 3, "data": []any{map[string]any{"id": "a"}, map[string]any{"id": "b"}}, "$skipToken": "next"})
		case "next":
			json.NewEncoder(w).Encode(map[string]any{"totalRecords": 3, "data": []any{map[string]any{"id": "c"}}})
		default:
			t.Errorf("unexpected skip token %v", body.Options["$skipToken"])
		}
	}))
	defer srv.Close()
	c, waits := testClient(t, srv)

	var ids []string
	n, err := c.Graph(context.Background(), "resources", GraphScope{}, func(r json.RawMessage) error {
		var v struct{ ID string }
		json.Unmarshal(r, &v)
		ids = append(ids, v.ID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || strings.Join(ids, ",") != "a,b,c" {
		t.Errorf("rows = %d %v", n, ids)
	}
	if len(*waits) != 2 || (*waits)[0] != 3*time.Second || (*waits)[1] != 4*time.Second {
		t.Errorf("waits = %v, want [3s 4s]: Retry-After, then the exhausted quota", *waits)
	}
}

// Checks that a long list of subscriptions is sent 1000 at a time.
func TestGraphSplitsSubscriptions(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Subscriptions []string }
		json.NewDecoder(r.Body).Decode(&body)
		sizes = append(sizes, len(body.Subscriptions))
		json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer srv.Close()
	c, _ := testClient(t, srv)
	subs := make([]string, 2500)
	for i := range subs {
		subs[i] = "s"
	}
	if _, err := c.Graph(context.Background(), "resources", GraphScope{Subscriptions: subs}, func(json.RawMessage) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 3 || sizes[0] != 1000 || sizes[1] != 1000 || sizes[2] != 500 {
		t.Errorf("request sizes = %v, want [1000 1000 500]", sizes)
	}
}

// Checks that a cost report is requested, waited for, and its file links returned.
func TestCostDetailsPollsUntilComplete(t *testing.T) {
	var polls atomic.Int32
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("POST /providers/Microsoft.Billing/billingAccounts/123/providers/Microsoft.CostManagement/generateCostDetailsReport",
		func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Metric     string
				TimePeriod struct{ Start, End string }
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Metric != "ActualCost" || body.TimePeriod.Start != "2026-11-01" || body.TimePeriod.End != "2026-11-30" {
				t.Errorf("body = %+v", body)
			}
			w.Header().Set("Location", srv.URL+"/op/1")
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(http.StatusAccepted)
		})
	mux.HandleFunc("GET /op/1", func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) < 3 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Write([]byte(`{"status":"Completed","manifest":{"blobCount":2,"blobs":[{"blobLink":"https://x/a.csv?sig=1","byteCount":10},{"blobLink":"https://x/b.csv?sig=2","byteCount":20}]}}`))
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	c, waits := testClient(t, srv)

	blobs, err := c.CostDetails(context.Background(), "/providers/Microsoft.Billing/billingAccounts/123/", "ActualCost",
		time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(blobs) != 2 || blobs[1].Link != "https://x/b.csv?sig=2" || blobs[1].ByteCount != 20 {
		t.Errorf("blobs = %+v", blobs)
	}
	if polls.Load() != 3 || (*waits)[0] != 20*time.Second {
		t.Errorf("polls = %d, waits = %v", polls.Load(), *waits)
	}
}

// Checks that a month without costs is not an error, but a failed report is.
func TestCostDetailsNoDataAndFailure(t *testing.T) {
	for _, tc := range []struct {
		status  string
		wantErr bool
	}{{"NoDataFound", false}, {"Failed", true}} {
		mux := http.NewServeMux()
		var srv *httptest.Server
		mux.HandleFunc("POST /subscriptions/s/providers/Microsoft.CostManagement/generateCostDetailsReport", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", srv.URL+"/op")
			w.WriteHeader(http.StatusAccepted)
		})
		mux.HandleFunc("GET /op", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"status":"` + tc.status + `","error":{"code":"X","message":"broke"}}`))
		})
		srv = httptest.NewServer(mux)
		c, _ := testClient(t, srv)
		blobs, err := c.CostDetails(context.Background(), "/subscriptions/s", "ActualCost", time.Now(), time.Now())
		if (err != nil) != tc.wantErr || len(blobs) != 0 {
			t.Errorf("%s: blobs %v, err %v", tc.status, blobs, err)
		}
		srv.Close()
	}
}

// Checks that "permission denied" (403) is not retried.
func TestDoGivesUpOnClientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	c, _ := testClient(t, srv)
	_, _, err := c.do(context.Background(), http.MethodGet, srv.URL, ARMScope, nil)
	if !IsStatus(err, http.StatusForbidden) || calls.Load() != 1 {
		t.Errorf("err = %v after %d calls; want one 403", err, calls.Load())
	}
}

// Checks that a server failure (503) is retried, but not forever.
func TestDoStopsAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c, _ := testClient(t, srv)
	c.MaxAttempts = 3
	_, _, err := c.do(context.Background(), http.MethodGet, srv.URL, ARMScope, nil)
	if !IsStatus(err, http.StatusServiceUnavailable) || calls.Load() != 3 {
		t.Errorf("err = %v after %d calls; want 503 after 3", err, calls.Load())
	}
}

// Checks the metrics request, and that times with no value are left out.
func TestMetricsBatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/eastus/subscriptions/sub1/metrics:getBatch" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if !strings.Contains(r.URL.RawQuery, "metricnames=Percentage%20CPU%2CAvailable%20Memory%20Bytes") {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-"+MetricsScope {
			t.Errorf("Authorization = %q", got)
		}
		var body struct{ ResourceIDs []string }
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.ResourceIDs) != 1 {
			t.Errorf("resourceids = %v", body.ResourceIDs)
		}
		w.Write([]byte(`{"values":[{"resourceid":"/subscriptions/sub1/vm1","value":[
			{"name":{"value":"Percentage CPU"},"unit":"Percent","errorCode":"Success","timeseries":[{"data":[
				{"timeStamp":"2026-11-01T00:00:00Z","average":5.5,"maximum":40},
				{"timeStamp":"2026-11-02T00:00:00Z"}]}]},
			{"name":{"value":"Available Memory Bytes"},"unit":"Bytes","errorCode":"Success","timeseries":[]}]}]}`))
	}))
	defer srv.Close()
	c, _ := testClient(t, srv)
	points, err := c.MetricsBatch(context.Background(), MetricsQuery{
		Subscription: "sub1", Region: "eastus", Namespace: "Microsoft.Compute/virtualMachines",
		Metrics: []string{"Percentage CPU", "Available Memory Bytes"}, Aggregations: []string{"average", "maximum"},
		Interval: "P1D", Start: time.Now().AddDate(0, 0, -2), End: time.Now(), ResourceIDs: []string{"/subscriptions/sub1/vm1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || *points[0].Average != 5.5 || *points[0].Maximum != 40 || points[0].Minimum != nil || points[0].Metric != "Percentage CPU" {
		t.Errorf("points = %+v; want one, the empty interval left out", points)
	}
}

// Checks the ways Azure writes how long to wait.
func TestParseWait(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"30": 30 * time.Second, "1.5": 1500 * time.Millisecond, "00:01:05": 65 * time.Second,
	} {
		if got, ok := parseWait(in); !ok || got != want {
			t.Errorf("parseWait(%q) = %v %v, want %v", in, got, ok, want)
		}
	}
	if _, ok := parseWait("soon"); ok {
		t.Error("parseWait(soon) should fail")
	}
}

// tokenCred hands out a token holding the given claims.
type tokenCred string

// GetToken returns the claims packed the way a real token holds them.
func (c tokenCred) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "h." + base64.RawURLEncoding.EncodeToString([]byte(c)) + ".s", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// Checks the name shown for a person, for an app, and for an app that may not read its own
// name.
func TestWhoamiName(t *testing.T) {
	for _, tc := range []struct {
		name, claims string
		status       int
		want         Account
		lookups      int
	}{
		{"person", `{"name":"Ada","upn":"ada@example.com","appid":"cli","tid":"t"}`, 200, Account{Name: "Ada", Username: "ada@example.com", TenantID: "t"}, 0},
		{"app", `{"appid":"app-1","tid":"t"}`, 200, Account{Name: "cost-reader", Username: "app-1", TenantID: "t"}, 1},
		{"app that may not read its name", `{"appid":"app-1","tid":"t"}`, 403, Account{Username: "app-1", TenantID: "t"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				lookups++
				if r.Method != http.MethodGet || r.URL.Path != "/v1.0/servicePrincipals(appId='app-1')" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"displayName":"cost-reader"}`))
			}))
			defer srv.Close()
			c := NewClient(tokenCred(tc.claims), slog.New(slog.DiscardHandler))
			c.MSGraphEndpoint = srv.URL
			got, err := c.Whoami(context.Background())
			if err != nil || got != tc.want {
				t.Errorf("Whoami = %+v, %v; want %+v", got, err, tc.want)
			}
			if lookups != tc.lookups {
				t.Errorf("name lookups = %d, want %d", lookups, tc.lookups)
			}
		})
	}
}
