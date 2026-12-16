package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const graphAPIVersion = "2022-10-01"

// GraphScope limits a Resource Graph query. Empty means every subscription the caller
// can read in its tenant.
type GraphScope struct {
	Subscriptions    []string
	ManagementGroups []string
}

type graphResponse struct {
	TotalRecords int64             `json:"totalRecords"`
	Data         []json.RawMessage `json:"data"`
	SkipToken    string            `json:"$skipToken"`
}

// Graph runs a Resource Graph query and calls row for every result, a page of up to
// 1000 at a time. The query should end with an order by, so paging is stable. It returns
// the number of rows.
func (c *Client) Graph(ctx context.Context, query string, scope GraphScope, row func(json.RawMessage) error) (int64, error) {
	if len(scope.Subscriptions) > 0 && len(scope.ManagementGroups) > 0 {
		return 0, fmt.Errorf("graph: give subscriptions or management groups, not both")
	}
	// A request names at most 1000 subscriptions.
	var chunks [][]string
	for subs := scope.Subscriptions; len(subs) > 0; {
		n := min(len(subs), 1000)
		chunks = append(chunks, subs[:n])
		subs = subs[n:]
	}
	if len(chunks) == 0 {
		chunks = [][]string{nil}
	}
	url := c.ARMEndpoint + "/providers/Microsoft.ResourceGraph/resources?api-version=" + graphAPIVersion
	var total int64
	for _, subs := range chunks {
		skip := ""
		for {
			options := map[string]any{"$top": 1000, "resultFormat": "objectArray"}
			if skip != "" {
				options["$skipToken"] = skip
			}
			body := map[string]any{"query": query, "options": options}
			if len(subs) > 0 {
				body["subscriptions"] = subs
			}
			if len(scope.ManagementGroups) > 0 {
				body["managementGroups"] = scope.ManagementGroups
			}
			resp, data, err := c.do(ctx, http.MethodPost, url, ARMScope, body)
			if err != nil {
				return total, err
			}
			var page graphResponse
			if err := json.Unmarshal(data, &page); err != nil {
				return total, fmt.Errorf("graph: read page: %w", err)
			}
			for _, r := range page.Data {
				if err := row(r); err != nil {
					return total, err
				}
			}
			total += int64(len(page.Data))
			c.log.Debug("graph page", "rows", len(page.Data), "total", total, "of", page.TotalRecords)
			// Resource Graph allows 15 queries per 5 seconds per user. Wait out an
			// exhausted quota instead of being throttled.
			if resp.Header.Get("x-ms-user-quota-remaining") == "0" {
				if wait, ok := parseWait(resp.Header.Get("x-ms-user-quota-resets-after")); ok && wait > 0 {
					if err := c.Sleep(ctx, min(wait, time.Minute)); err != nil {
						return total, err
					}
				}
			}
			if page.SkipToken == "" {
				break
			}
			skip = page.SkipToken
		}
	}
	return total, nil
}
