-- The 30 most-used tag keys: how many resources carry each themselves, how many have it
-- once resource group and subscription tags are counted, and how much of the last 30
-- days' cost those resources account for.
WITH totals AS (
    SELECT count(*) AS resources, sum(cost_30d) AS cost FROM resource_overview
)
SELECT e.tag_key,
       count(*) FILTER (WHERE e.source = 'resource') AS own,
       count(*) AS with_inherited,
       round(100.0 * count(*) / any_value(t.resources), 1) AS pct_of_resources,
       round(sum(o.cost_30d), 2) AS cost_30d,
       round(100.0 * sum(o.cost_30d) / any_value(t.cost), 1) AS pct_of_cost
FROM effective_resource_tags e
JOIN resource_overview o USING (resource_id)
CROSS JOIN totals t
GROUP BY e.tag_key
ORDER BY with_inherited DESC
LIMIT 30;
