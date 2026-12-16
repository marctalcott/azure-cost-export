package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const metricsAPIVersion = "2024-02-01"

// MetricsBatchSize is the most resources one batch request may name.
const MetricsBatchSize = 50

// MetricPoint is one value of one metric for one resource and interval.
type MetricPoint struct {
	ResourceID string    `json:"resourceId"`
	Namespace  string    `json:"namespace"`
	Metric     string    `json:"metric"`
	Unit       string    `json:"unit"`
	Time       time.Time `json:"ts"`
	Average    *float64  `json:"average"`
	Minimum    *float64  `json:"minimum"`
	Maximum    *float64  `json:"maximum"`
	Total      *float64  `json:"total"`
	Count      *float64  `json:"count"`
}

// MetricsQuery asks for metrics of up to 50 resources that share a subscription, region
// and resource type.
type MetricsQuery struct {
	Subscription string
	Region       string // as Resource Graph gives it, such as eastus
	Namespace    string // the resource type, such as Microsoft.Compute/virtualMachines
	Metrics      []string
	Aggregations []string // average, minimum, maximum, total, count
	Interval     string   // ISO 8601, such as P1D or PT1H
	Start, End   time.Time
	ResourceIDs  []string
}

type metricsBatchResponse struct {
	Values []struct {
		ResourceID string `json:"resourceid"`
		Namespace  string `json:"namespace"`
		Value      []struct {
			Name struct {
				Value string `json:"value"`
			} `json:"name"`
			Unit       string `json:"unit"`
			ErrorCode  string `json:"errorCode"`
			Timeseries []struct {
				Data []struct {
					TimeStamp time.Time `json:"timeStamp"`
					Average   *float64  `json:"average"`
					Minimum   *float64  `json:"minimum"`
					Maximum   *float64  `json:"maximum"`
					Total     *float64  `json:"total"`
					Count     *float64  `json:"count"`
				} `json:"data"`
			} `json:"timeseries"`
		} `json:"value"`
	} `json:"values"`
}

// MetricsBatch reads metrics with the Azure Monitor batch API. Intervals with no value
// at all are left out.
func (c *Client) MetricsBatch(ctx context.Context, q MetricsQuery) ([]MetricPoint, error) {
	if len(q.ResourceIDs) == 0 {
		return nil, nil
	}
	if len(q.ResourceIDs) > MetricsBatchSize {
		return nil, fmt.Errorf("metrics: %d resources in one batch, at most %d", len(q.ResourceIDs), MetricsBatchSize)
	}
	// Metric names hold spaces ("Percentage CPU"), which must be %20, not +.
	esc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	u := fmt.Sprintf("%s/subscriptions/%s/metrics:getBatch?api-version=%s&metricnamespace=%s&metricnames=%s&starttime=%s&endtime=%s&interval=%s&aggregation=%s",
		c.MetricsEndpoint(q.Region), q.Subscription, metricsAPIVersion,
		esc(q.Namespace), esc(strings.Join(q.Metrics, ",")),
		esc(q.Start.UTC().Format(time.RFC3339)), esc(q.End.UTC().Format(time.RFC3339)),
		esc(q.Interval), esc(strings.Join(q.Aggregations, ",")))
	_, data, err := c.do(ctx, http.MethodPost, u, MetricsScope, map[string]any{"resourceids": q.ResourceIDs})
	if err != nil {
		return nil, err
	}
	var r metricsBatchResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("metrics: read response: %w", err)
	}
	var points []MetricPoint
	for _, v := range r.Values {
		for _, m := range v.Value {
			if m.ErrorCode != "" && !strings.EqualFold(m.ErrorCode, "Success") {
				c.log.Debug("metric error", "resource", v.ResourceID, "metric", m.Name.Value, "code", m.ErrorCode)
				continue
			}
			for _, ts := range m.Timeseries {
				for _, d := range ts.Data {
					if d.Average == nil && d.Minimum == nil && d.Maximum == nil && d.Total == nil && d.Count == nil {
						continue
					}
					points = append(points, MetricPoint{
						ResourceID: v.ResourceID, Namespace: q.Namespace, Metric: m.Name.Value, Unit: m.Unit,
						Time: d.TimeStamp, Average: d.Average, Minimum: d.Minimum, Maximum: d.Maximum,
						Total: d.Total, Count: d.Count,
					})
				}
			}
		}
	}
	return points, nil
}
