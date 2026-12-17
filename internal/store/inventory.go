package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// NDJSONWriter writes one JSON value per line, for bulk loading.
type NDJSONWriter struct {
	f    *os.File
	w    *bufio.Writer
	Path string
	Rows int64
}

// CreateRaw creates a file under the data directory's raw folder, replacing any
// earlier one of the same name.
func (s *Store) CreateRaw(name string) (*NDJSONWriter, error) {
	path := filepath.Join(s.dataDir, "raw", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &NDJSONWriter{f: f, w: bufio.NewWriterSize(f, 1<<20), Path: path}, nil
}

// WriteRaw writes a JSON value as it is.
func (w *NDJSONWriter) WriteRaw(row json.RawMessage) error {
	if _, err := w.w.Write(row); err != nil {
		return err
	}
	w.Rows++
	return w.w.WriteByte('\n')
}

// Write writes v as JSON.
func (w *NDJSONWriter) Write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.WriteRaw(b)
}

// Close writes out anything still in memory and closes the file.
func (w *NDJSONWriter) Close() error {
	if err := w.w.Flush(); err != nil {
		w.f.Close()
		return err
	}
	return w.f.Close()
}

// readJSON reads a newline-delimited JSON file with the given columns.
func readJSON(path string, columns map[string]string) string {
	cols := make([]string, 0, len(columns))
	for name, typ := range columns {
		cols = append(cols, lit(name)+": "+lit(typ))
	}
	return fmt.Sprintf("read_json(%s, format='newline_delimited', columns={%s})", lit(path), strings.Join(cols, ", "))
}

// replace empties table and loads it from a file, in one transaction.
func (s *Store) replace(ctx context.Context, table string, w *NDJSONWriter, insert string, args ...any) (int64, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
		if w.Rows == 0 {
			return nil
		}
		res, err := tx.ExecContext(ctx, insert, args...)
		if err != nil {
			return fmt.Errorf("load %s: %w", table, err)
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

var resourceColumns = map[string]string{
	"id": "VARCHAR", "name": "VARCHAR", "type": "VARCHAR", "kind": "VARCHAR", "location": "VARCHAR",
	"resourceGroup": "VARCHAR", "subscriptionId": "VARCHAR", "tenantId": "VARCHAR", "managedBy": "VARCHAR",
	"sku": "JSON", "plan": "JSON", "zones": "JSON", "tags": "JSON", "properties": "JSON",
}

// ReplaceResources replaces the resources table with the rows written to w.
func (s *Store) ReplaceResources(ctx context.Context, w *NDJSONWriter, at time.Time) (int64, error) {
	return s.replace(ctx, "resources", w, `INSERT INTO resources
SELECT lower(id), id, name, lower(type), kind, lower(location), lower(resourceGroup), lower(subscriptionId),
       tenantId, managedBy, sku, plan, zones, tags, properties, ?
FROM `+readJSON(w.Path, resourceColumns)+`
QUALIFY row_number() OVER (PARTITION BY lower(id)) = 1`, at.UTC())
}

var containerColumns = map[string]string{
	"id": "VARCHAR", "name": "VARCHAR", "type": "VARCHAR", "location": "VARCHAR", "resourceGroup": "VARCHAR",
	"subscriptionId": "VARCHAR", "tenantId": "VARCHAR", "tags": "JSON", "properties": "JSON",
}

// ReplaceContainers replaces the resource_containers table with the rows written to w.
func (s *Store) ReplaceContainers(ctx context.Context, w *NDJSONWriter, at time.Time) (int64, error) {
	return s.replace(ctx, "resource_containers", w, `INSERT INTO resource_containers
SELECT lower(id), name, lower(type), lower(location), lower(resourceGroup), lower(subscriptionId),
       tenantId, tags, properties, ?
FROM `+readJSON(w.Path, containerColumns)+`
QUALIFY row_number() OVER (PARTITION BY lower(id)) = 1`, at.UTC())
}

var advisorColumns = map[string]string{
	"id": "VARCHAR", "name": "VARCHAR", "subscriptionId": "VARCHAR", "resourceGroup": "VARCHAR", "properties": "JSON",
}

// ReplaceAdvisor replaces the advisor_recommendations table with the rows written to w.
func (s *Store) ReplaceAdvisor(ctx context.Context, w *NDJSONWriter, at time.Time) (int64, error) {
	return s.replace(ctx, "advisor_recommendations", w, `INSERT INTO advisor_recommendations
SELECT lower(id), name, lower(subscriptionId), lower(resourceGroup), properties, ?
FROM `+readJSON(w.Path, advisorColumns)+`
QUALIFY row_number() OVER (PARTITION BY lower(id)) = 1`, at.UTC())
}

// MetricTarget is a resource to read metrics for.
type MetricTarget struct {
	ID, Subscription, Location, Type string
}

// MetricTargets lists the resources of the given types (lower case) from the last
// inventory, ordered so that resources sharing a subscription, region and type are
// together.
func (s *Store) MetricTargets(ctx context.Context, types []string) ([]MetricTarget, error) {
	if len(types) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(types))
	for i, t := range types {
		quoted[i] = lit(strings.ToLower(t))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, subscription_id, location, type FROM resources
WHERE type IN (`+strings.Join(quoted, ", ")+`) AND coalesce(location, '') NOT IN ('', 'global')
ORDER BY subscription_id, location, type, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MetricTarget
	for rows.Next() {
		var t MetricTarget
		if err := rows.Scan(&t.ID, &t.Subscription, &t.Location, &t.Type); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

var metricColumns = map[string]string{
	"resourceId": "VARCHAR", "namespace": "VARCHAR", "metric": "VARCHAR", "unit": "VARCHAR", "ts": "VARCHAR",
	"average": "DOUBLE", "minimum": "DOUBLE", "maximum": "DOUBLE", "total": "DOUBLE", "count": "DOUBLE",
}

// ReplaceMetrics replaces the metrics of the given namespaces between start and end
// with the rows written to w.
func (s *Store) ReplaceMetrics(ctx context.Context, w *NDJSONWriter, namespaces []string, start, end time.Time) (int64, error) {
	quoted := make([]string, len(namespaces))
	for i, n := range namespaces {
		quoted[i] = lit(strings.ToLower(n))
	}
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if len(quoted) > 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM metrics WHERE ts >= ? AND ts < ? AND lower(namespace) IN ("+
				strings.Join(quoted, ", ")+")", start.UTC(), end.UTC()); err != nil {
				return err
			}
		}
		if w.Rows == 0 {
			return nil
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO metrics
SELECT lower(resourceId), namespace, metric, unit, TRY_CAST(left(ts, 19) AS TIMESTAMP),
       average, minimum, maximum, total, count
FROM `+readJSON(w.Path, metricColumns))
		if err != nil {
			return fmt.Errorf("load metrics: %w", err)
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}
