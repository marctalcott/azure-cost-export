-- Cost in the last month loaded for resources that are no longer in the inventory:
-- deleted since, or charges that belong to no resource.
SELECT c.subscription_name, c.resource_group, c.resource_type, c.resource_name,
       round(sum(c.cost), 2) AS cost
FROM costs c
LEFT JOIN resources r USING (resource_id)
WHERE c.metric = 'ActualCost'
  AND c.period = (SELECT max(period) FROM costs)
  AND r.resource_id IS NULL
GROUP BY ALL
ORDER BY cost DESC;
