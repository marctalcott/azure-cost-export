package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const costAPIVersion = "2023-11-01"

// CostBlob is one file of a cost details report: a pre-signed link to a CSV.
type CostBlob struct {
	Link      string `json:"blobLink"`
	ByteCount int64  `json:"byteCount"`
}

type costReport struct {
	Status   string `json:"status"`
	Manifest struct {
		Blobs []CostBlob `json:"blobs"`
	} `json:"manifest"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// CostDetails asks Cost Management for a cost details report and waits for it. The scope
// is a billing account, billing profile, enrollment, management group or subscription,
// such as /providers/Microsoft.Billing/billingAccounts/1234567. metric is ActualCost or
// AmortizedCost. start and end are inclusive dates no more than a month apart.
// It returns no blobs when Azure has no data for the period.
func (c *Client) CostDetails(ctx context.Context, scope, metric string, start, end time.Time) ([]CostBlob, error) {
	url := c.ARMEndpoint + strings.TrimRight(scope, "/") +
		"/providers/Microsoft.CostManagement/generateCostDetailsReport?api-version=" + costAPIVersion
	body := map[string]any{
		"metric": metric,
		"timePeriod": map[string]string{
			"start": start.Format(time.DateOnly),
			"end":   end.Format(time.DateOnly),
		},
	}
	resp, data, err := c.do(ctx, http.MethodPost, url, ARMScope, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode == http.StatusOK && len(data) > 0 {
		if blobs, done, err := parseCostReport(data); done || err != nil {
			return blobs, err
		}
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		loc = resp.Header.Get("Azure-AsyncOperation")
	}
	if loc == "" {
		return nil, fmt.Errorf("cost details: status %d with no operation to follow: %s", resp.StatusCode, data)
	}
	c.log.Info("cost report requested", "scope", scope, "metric", metric,
		"start", start.Format(time.DateOnly), "end", end.Format(time.DateOnly))
	for {
		wait, ok := parseWait(resp.Header.Get("Retry-After"))
		if !ok || wait <= 0 {
			wait = 10 * time.Second
		}
		if err := c.Sleep(ctx, min(wait, time.Minute)); err != nil {
			return nil, err
		}
		resp, data, err = c.do(ctx, http.MethodGet, loc, ARMScope, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusAccepted {
			continue
		}
		if resp.StatusCode == http.StatusNoContent {
			return nil, nil
		}
		blobs, done, err := parseCostReport(data)
		if done || err != nil {
			return blobs, err
		}
	}
}

// parseCostReport reports done when the report has finished, with or without data.
func parseCostReport(data []byte) ([]CostBlob, bool, error) {
	var r costReport
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, false, fmt.Errorf("cost details: read status: %w: %s", err, data)
	}
	switch strings.ToLower(r.Status) {
	case "completed":
		return r.Manifest.Blobs, true, nil
	case "nodatafound":
		return nil, true, nil
	case "failed", "timedout", "canceled", "cancelled":
		msg := string(data)
		if r.Error != nil {
			msg = r.Error.Code + ": " + r.Error.Message
		}
		return nil, true, fmt.Errorf("cost details report %s: %s", r.Status, msg)
	}
	return nil, false, nil
}

// Download saves a pre-signed blob link to path, retrying a failed transfer from the
// start. The file is written beside path and renamed, so path is never half written.
func (c *Client) Download(ctx context.Context, link, path string) error {
	var err error
	for attempt := 1; attempt <= c.MaxAttempts; attempt++ {
		if err = c.downloadOnce(ctx, link, path); err == nil || ctx.Err() != nil {
			return err
		}
		wait := retryAfter(nil, attempt)
		c.log.Warn("retrying download", "url", trimQuery(link), "attempt", attempt, "wait", wait, "err", err)
		if err := c.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	return err
}

// downloadOnce makes one attempt at saving link to path. It sends no token, because the
// link itself carries the permission to read the file.
func (c *Client) downloadOnce(ctx context.Context, link, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return &HTTPError{Method: http.MethodGet, URL: trimQuery(link), Status: resp.StatusCode, Body: string(data)}
	}
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
