-- Actual cost per meter category (the service, as the invoice names it) and month.
SELECT period, meter_category, round(sum(cost), 2) AS cost
FROM costs
WHERE metric = 'ActualCost'
GROUP BY ALL
ORDER BY period DESC, cost DESC;
