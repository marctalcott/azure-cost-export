package azure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Tenant is a directory the signed-in account belongs to.
type Tenant struct {
	ID            string `json:"tenantId"`
	DisplayName   string `json:"displayName"`
	DefaultDomain string `json:"defaultDomain"`
}

// Subscription is a subscription the caller can read.
type Subscription struct {
	ID       string `json:"subscriptionId"`
	Name     string `json:"displayName"`
	State    string `json:"state"`
	TenantID string `json:"tenantId"`
}

// BillingAccount is a billing account the caller can read.
type BillingAccount struct {
	ID            string `json:"id"` // the scope, /providers/Microsoft.Billing/billingAccounts/...
	Name          string `json:"name"`
	DisplayName   string `json:"displayName"`
	AgreementType string `json:"agreementType"`
}

// list follows nextLink through every page of an ARM list call.
func (c *Client) list(ctx context.Context, url string, item func(json.RawMessage) error) error {
	for url != "" {
		_, data, err := c.do(ctx, http.MethodGet, url, ARMScope, nil)
		if err != nil {
			return err
		}
		var page struct {
			Value    []json.RawMessage `json:"value"`
			NextLink string            `json:"nextLink"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return fmt.Errorf("read %s: %w", trimQuery(url), err)
		}
		for _, v := range page.Value {
			if err := item(v); err != nil {
				return err
			}
		}
		url = page.NextLink
	}
	return nil
}

// Tenants lists the directories the signed-in account belongs to.
func (c *Client) Tenants(ctx context.Context) ([]Tenant, error) {
	var out []Tenant
	err := c.list(ctx, c.ARMEndpoint+"/tenants?api-version=2022-12-01", func(v json.RawMessage) error {
		var t Tenant
		if err := json.Unmarshal(v, &t); err != nil {
			return err
		}
		if t.DisplayName == "" {
			t.DisplayName = t.ID
		}
		out = append(out, t)
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].DisplayName) < strings.ToLower(out[j].DisplayName) })
	return out, err
}

// Subscriptions lists the subscriptions in the client's directory.
func (c *Client) Subscriptions(ctx context.Context) ([]Subscription, error) {
	var out []Subscription
	err := c.list(ctx, c.ARMEndpoint+"/subscriptions?api-version=2022-12-01", func(v json.RawMessage) error {
		var s Subscription
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		if c.TenantID == "" || strings.EqualFold(s.TenantID, c.TenantID) {
			out = append(out, s)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, err
}

// BillingAccounts lists the billing accounts the caller can read. Most people can read
// none, which is not an error.
func (c *Client) BillingAccounts(ctx context.Context) ([]BillingAccount, error) {
	var out []BillingAccount
	err := c.list(ctx, c.ARMEndpoint+"/providers/Microsoft.Billing/billingAccounts?api-version=2024-04-01", func(v json.RawMessage) error {
		var a struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Properties struct {
				DisplayName   string `json:"displayName"`
				AgreementType string `json:"agreementType"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(v, &a); err != nil {
			return err
		}
		out = append(out, BillingAccount{ID: a.ID, Name: a.Name, DisplayName: a.Properties.DisplayName, AgreementType: a.Properties.AgreementType})
		return nil
	})
	if IsStatus(err, http.StatusForbidden) || IsStatus(err, http.StatusUnauthorized) {
		return nil, nil
	}
	return out, err
}

// Account is who a token belongs to.
type Account struct {
	Name     string `json:"name"`
	Username string `json:"username"`
	TenantID string `json:"tenantId"`
}

// Whoami reads the signed-in account from an Azure Resource Manager token. The token is
// only decoded, not verified: it is used for display.
func (c *Client) Whoami(ctx context.Context) (Account, error) {
	tok, err := c.token(ctx, ARMScope)
	if err != nil {
		return Account{}, err
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return Account{}, fmt.Errorf("unexpected token format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Account{}, fmt.Errorf("read token: %w", err)
	}
	var claims struct {
		Name       string `json:"name"`
		UPN        string `json:"upn"`
		UniqueName string `json:"unique_name"`
		AppID      string `json:"appid"`
		TID        string `json:"tid"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Account{}, fmt.Errorf("read token: %w", err)
	}
	a := Account{Name: claims.Name, Username: claims.UPN, TenantID: claims.TID}
	if a.Username == "" {
		a.Username = claims.UniqueName
	}
	if a.Username == "" {
		a.Username = claims.AppID // a service principal or managed identity
		if a.Name == "" && claims.AppID != "" {
			a.Name = c.appName(ctx, claims.AppID)
		}
	}
	return a, nil
}

// appName is the display name of a service principal or managed identity, whose tokens
// hold only its id. It is empty when the directory does not let the app read it.
func (c *Client) appName(ctx context.Context, appID string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := c.MSGraphEndpoint + "/v1.0/servicePrincipals(appId='" + url.PathEscape(appID) + "')?$select=displayName"
	_, data, err := c.do(ctx, http.MethodGet, u, MSGraphScope, nil)
	var sp struct {
		DisplayName string `json:"displayName"`
	}
	if err == nil {
		err = json.Unmarshal(data, &sp)
	}
	if err != nil {
		c.log.Info("could not read the app's name", "app", appID, "err", err)
		return ""
	}
	return sp.DisplayName
}
