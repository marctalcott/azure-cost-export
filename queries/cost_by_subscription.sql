-- Actual cost per subscription for each month loaded, with its management group.
SELECT c.period,
       coalesce(s.management_group, '') AS management_group,
       c.subscription_id,
       any_value(coalesce(s.name, c.subscription_name)) AS subscription,
       round(sum(c.cost), 2) AS cost,
       any_value(c.currency) AS currency
FROM costs c
LEFT JOIN subscriptions s USING (subscription_id)
WHERE c.metric = 'ActualCost'
GROUP BY ALL
ORDER BY c.period DESC, cost DESC;
