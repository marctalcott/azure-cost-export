// Package server is the local API behind the desktop app. It listens on 127.0.0.1
// only, and every request must carry the token printed at start-up, so other programs
// and web pages cannot use it.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"azure-cost-export/internal/azure"
	"azure-cost-export/internal/store"
)

// SubRef is a subscription as the app shows it.
type SubRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Config is what the user chose in the setup steps. It is saved in the work folder.
type Config struct {
	AuthMethod    string    `json:"authMethod"` // cli or browser
	TenantID      string    `json:"tenantId"`
	TenantName    string    `json:"tenantName"`
	Subscriptions []SubRef  `json:"subscriptions"`
	CostSource    string    `json:"costSource"` // billing or subscriptions
	BillingScope  string    `json:"billingScope"`
	BillingName   string    `json:"billingName"`
	Months        int       `json:"months"`
	MetricDays    int       `json:"metricDays"`
	LastSync      time.Time `json:"lastSync,omitzero"`
}

// Server holds the signed-in credential, the saved choices and the data load.
type Server struct {
	workdir string
	token   string
	store   *store.Store
	log     *slog.Logger

	mu      sync.Mutex
	cfg     Config
	cred    azcore.TokenCredential
	method  string
	account *azure.Account
	client  *azure.Client
	sync    *syncJob

	// newCredential makes the credential for a sign-in method; tests replace it.
	newCredential func(method string) (azcore.TokenCredential, error)
	// newClient makes an Azure client; tests point it at a fake Azure.
	newClient func(cred azcore.TokenCredential, log *slog.Logger) *azure.Client
}

// New opens the database in workdir and loads the saved configuration.
func New(ctx context.Context, workdir string, log *slog.Logger) (*Server, error) {
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, filepath.Join(workdir, "azcost.duckdb"), filepath.Join(workdir, "data"))
	if err != nil {
		return nil, err
	}
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	s := &Server{
		workdir: workdir, token: hex.EncodeToString(tok), store: st, log: log,
		newCredential: defaultCredential, newClient: azure.NewClient,
	}
	s.cfg = Config{Months: 3, MetricDays: 30}
	if b, err := os.ReadFile(s.configPath()); err == nil {
		if err := json.Unmarshal(b, &s.cfg); err != nil {
			log.Warn("ignoring unreadable settings", "err", err)
		}
	}
	return s, nil
}

// Resume signs in again the way the user last did, when that needs no prompt: the
// Azure CLI keeps its own sign-in. A browser sign-in waits for the user to ask.
func (s *Server) Resume(ctx context.Context) {
	if s.cfg.AuthMethod != "cli" {
		return
	}
	if err := s.signIn(ctx, "cli"); err != nil {
		s.log.Warn("Azure CLI sign-in not available", "err", err)
	}
}

// Close closes the database.
func (s *Server) Close() error { return s.store.Close() }

// Token is the secret every request must send in the X-Token header.
func (s *Server) Token() string { return s.token }

// Store is the database, for tests.
func (s *Server) Store() *store.Store { return s.store }

// configPath is where the app's settings are saved.
func (s *Server) configPath() string { return filepath.Join(s.workdir, "settings.json") }

// saveConfig writes the settings to disk. It writes a temporary file and renames it, so a
// crash cannot leave a half-written one. The file holds no passwords or tokens.
func (s *Server) saveConfig() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.configPath())
}

// defaultCredential prepares a sign-in with the Azure CLI's account ("cli") or a browser
// ("browser"). Nothing is asked until the first token is needed.
func defaultCredential(method string) (azcore.TokenCredential, error) {
	switch method {
	case "cli":
		return azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{
			AdditionallyAllowedTenants: []string{"*"},
		})
	case "browser":
		return azidentity.NewInteractiveBrowserCredential(&azidentity.InteractiveBrowserCredentialOptions{
			TenantID:                   "organizations",
			AdditionallyAllowedTenants: []string{"*"},
		})
	}
	return nil, fmt.Errorf("unknown sign-in method %q", method)
}

// signIn makes a credential and proves it works by reading who it belongs to. For the
// browser method this opens the sign-in page and waits for it.
func (s *Server) signIn(ctx context.Context, method string) error {
	cred, err := s.newCredential(method)
	if err != nil {
		return err
	}
	client := s.newClient(cred, s.log)
	s.mu.Lock()
	client.TenantID = s.cfg.TenantID
	s.mu.Unlock()
	acct, err := client.Whoami(ctx)
	if err != nil && client.TenantID != "" {
		// The saved directory may need its own sign-in; fall back to the home one.
		client.TenantID = ""
		acct, err = client.Whoami(ctx)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cred, s.method, s.account, s.client = cred, method, &acct, client
	return nil
}

// Handler serves the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/signin", s.handleSignIn)
	mux.HandleFunc("POST /api/signout", s.handleSignOut)
	mux.HandleFunc("GET /api/tenants", s.handleTenants)
	mux.HandleFunc("POST /api/tenant", s.handleTenant)
	mux.HandleFunc("GET /api/subscriptions", s.handleSubscriptions)
	mux.HandleFunc("GET /api/billing-accounts", s.handleBillingAccounts)
	mux.HandleFunc("POST /api/config", s.handleConfig)
	mux.HandleFunc("POST /api/sync", s.handleSyncStart)
	mux.HandleFunc("GET /api/sync", s.handleSyncStatus)
	mux.HandleFunc("POST /api/sync/cancel", s.handleSyncCancel)
	mux.HandleFunc("POST /api/report", s.handleReport)
	return s.authorize(mux)
}

// authorize wraps every request and refuses any without the right secret token, so other
// programs on this computer cannot use the server.
func (s *Server) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(s.token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Serve listens on 127.0.0.1 at port (0 picks a free one) and reports the address
// through ready before serving.
func (s *Server) Serve(ctx context.Context, port int, ready func(addr *net.TCPAddr)) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		s.cancelSync()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	ready(ln.Addr().(*net.TCPAddr))
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ---- helpers ----

// writeJSON sends v to the app as JSON.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// writeError sends the app an error message with an HTTP status code.
func writeError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": friendly(err)})
}

// friendly turns common Azure failures into something a person can act on.
func friendly(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "AADSTS50076"), strings.Contains(msg, "AADSTS50079"):
		return "This directory requires multi-factor authentication. Sign in with the browser option, or run `az login --tenant <id>` and try again."
	case strings.Contains(msg, "az login"), strings.Contains(msg, "Azure CLI not found"):
		return "The Azure CLI is not signed in. Run `az login` in a terminal, or sign in with the browser option."
	case strings.Contains(msg, "AuthorizationFailed"), strings.Contains(msg, ": 403 "):
		return "Your account does not have permission for this. " + shorten(msg, 300)
	}
	return shorten(msg, 600)
}

// shorten cuts s to n bytes, adding "…" if anything was dropped.
func shorten(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// readJSON reads a request's JSON body (up to 1 MB) into v. An empty body is fine.
func readJSON(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, v)
}

// azureClient is the signed-in client, or an error saying to sign in.
func (s *Server) azureClient() (*azure.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil, errors.New("not signed in")
	}
	return s.client, nil
}

// ---- handlers ----

type stateResponse struct {
	Config   Config         `json:"config"`
	SignedIn bool           `json:"signedIn"`
	Method   string         `json:"method,omitempty"`
	Account  *azure.Account `json:"account,omitempty"`
	HasData  bool           `json:"hasData"`
	Sync     *syncStatus    `json:"sync,omitempty"`
}

// handleState answers GET /api/state: the settings, who is signed in, whether any data is
// loaded, and how a load is going. Each handle... function below answers one address;
// Handler lists which.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	var n int64
	s.store.DB().QueryRowContext(r.Context(), "SELECT (SELECT count(*) FROM costs) + (SELECT count(*) FROM resources)").Scan(&n)
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := stateResponse{Config: s.cfg, SignedIn: s.client != nil, Method: s.method, Account: s.account, HasData: n > 0}
	if s.sync != nil {
		st := s.sync.snapshot()
		resp.Sync = &st
	}
	writeJSON(w, resp)
}

// handleSignIn signs in to Azure, waiting up to five minutes, and remembers the method.
func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string `json:"method"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	if err := s.signIn(ctx, req.Method); err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	s.mu.Lock()
	s.cfg.AuthMethod = req.Method
	err := s.saveConfig()
	acct := s.account
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, acct)
}

// handleSignOut forgets the account. Data already loaded stays on this computer, and the
// Azure CLI stays signed in.
func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.cred, s.client, s.account, s.method = nil, nil, nil, ""
	s.cfg.AuthMethod = ""
	err := s.saveConfig()
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handleTenants lists the directories (tenants) the account belongs to.
func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cred := s.cred
	s.mu.Unlock()
	if cred == nil {
		writeError(w, http.StatusUnauthorized, errors.New("not signed in"))
		return
	}
	// List from the account's home directory, whichever one is chosen.
	tenants, err := s.newClient(cred, s.log).Tenants(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, tenants)
}

// handleTenant switches to the chosen directory. Choosing a different one clears the saved
// subscriptions and billing account, which belong to the old one.
func (s *Server) handleTenant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TenantID string `json:"tenantId"`
		Name     string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil || req.TenantID == "" {
		writeError(w, http.StatusBadRequest, errors.New("tenantId is required"))
		return
	}
	s.mu.Lock()
	cred := s.cred
	s.mu.Unlock()
	if cred == nil {
		writeError(w, http.StatusUnauthorized, errors.New("not signed in"))
		return
	}
	// A client of its own: the directory's tokens are cached apart from the home
	// directory's, and signing in to it may ask for MFA.
	client := s.newClient(cred, s.log)
	client.TenantID = req.TenantID
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	acct, err := client.Whoami(ctx)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.TenantID != req.TenantID {
		s.cfg.Subscriptions = nil
		s.cfg.BillingScope, s.cfg.BillingName = "", ""
	}
	s.client, s.account = client, &acct
	s.cfg.TenantID, s.cfg.TenantName = req.TenantID, req.Name
	if err := s.saveConfig(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, acct)
}

// handleSubscriptions lists the subscriptions the account can read.
func (s *Server) handleSubscriptions(w http.ResponseWriter, r *http.Request) {
	c, err := s.azureClient()
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	subs, err := c.Subscriptions(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if subs == nil {
		subs = []azure.Subscription{}
	}
	writeJSON(w, subs)
}

// handleBillingAccounts lists the billing accounts the account can read, often none.
func (s *Server) handleBillingAccounts(w http.ResponseWriter, r *http.Request) {
	c, err := s.azureClient()
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	accts, err := c.BillingAccounts(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if accts == nil {
		accts = []azure.BillingAccount{}
	}
	writeJSON(w, accts)
}

// handleConfig checks and saves the choices made during setup. It does not load any data.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Subscriptions []SubRef `json:"subscriptions"`
		CostSource    string   `json:"costSource"`
		BillingScope  string   `json:"billingScope"`
		BillingName   string   `json:"billingName"`
		Months        int      `json:"months"`
		MetricDays    int      `json:"metricDays"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	switch {
	case len(req.Subscriptions) == 0:
		writeError(w, http.StatusBadRequest, errors.New("choose at least one subscription"))
		return
	case req.CostSource != "billing" && req.CostSource != "subscriptions":
		writeError(w, http.StatusBadRequest, errors.New("costSource must be billing or subscriptions"))
		return
	case req.CostSource == "billing" && !strings.HasPrefix(strings.ToLower(req.BillingScope), "/providers/microsoft.billing/"):
		writeError(w, http.StatusBadRequest, errors.New("choose a billing account"))
		return
	case req.Months < 1 || req.Months > 13:
		writeError(w, http.StatusBadRequest, errors.New("months must be 1 to 13"))
		return
	case req.MetricDays < 7 || req.MetricDays > 93:
		writeError(w, http.StatusBadRequest, errors.New("metric days must be 7 to 93"))
		return
	}
	ids := make([]string, len(req.Subscriptions))
	for i, sub := range req.Subscriptions {
		ids[i] = sub.ID
	}
	if err := s.store.SetSelectedSubscriptions(r.Context(), ids); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Subscriptions = req.Subscriptions
	s.cfg.CostSource = req.CostSource
	s.cfg.BillingScope, s.cfg.BillingName = req.BillingScope, req.BillingName
	if req.CostSource != "billing" {
		s.cfg.BillingScope, s.cfg.BillingName = "", ""
	}
	s.cfg.Months, s.cfg.MetricDays = req.Months, req.MetricDays
	if err := s.saveConfig(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, s.cfg)
}

// handleReport runs a report, such as "overview", on the local database. It does not
// contact Azure.
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string   `json:"name"`
		Subscriptions []string `json:"subscriptions"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	tables, err := s.store.Report(r.Context(), req.Name, req.Subscriptions)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, tables)
}
