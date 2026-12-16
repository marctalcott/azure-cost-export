-- Resources whose CPU never passed 20% over the metrics loaded, with their cost: the
-- first candidates for a smaller size or tier.
SELECT o.name, o.type, o.subscription_name, o.sku_name, m.metric,
       round(m.avg_of_average, 1) AS avg_pct, round(m.peak, 1) AS peak_pct,
       round(o.cost_30d, 2) AS cost_30d
FROM metrics_summary m
JOIN resource_overview o USING (resource_id)
WHERE m.metric IN ('Percentage CPU', 'cpu_percent', 'CpuPercentage', 'dtu_consumption_percent', 'node_cpu_usage_percentage', 'percentProcessorTime')
  AND m.peak < 20
ORDER BY o.cost_30d DESC NULLS LAST;
