-- Actual cost per value of one tag. Change 'team' to the tag your organization uses,
-- such as owner, costCenter or env. Cost with no such tag shows as (untagged).
SELECT period,
       coalesce(tags ->> '$.team', '(untagged)') AS team,
       round(sum(cost), 2) AS cost
FROM costs
WHERE metric = 'ActualCost'
GROUP BY ALL
ORDER BY period DESC, cost DESC;
