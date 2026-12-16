-- How each subscription's cost changed between the last two months loaded, biggest
-- increases first. The latest month may be partial: compare like with like.
WITH m AS (
    SELECT period, subscription_id, any_value(subscription_name) AS subscription, sum(cost) AS cost
    FROM costs WHERE metric = 'ActualCost'
    GROUP BY ALL
),
p AS (SELECT max(period) AS cur, max(period) FILTER (WHERE period < (SELECT max(period) FROM m)) AS prev FROM m)
SELECT coalesce(a.subscription, b.subscription) AS subscription,
       round(b.cost, 2) AS previous,
       round(a.cost, 2) AS latest,
       round(coalesce(a.cost, 0) - coalesce(b.cost, 0), 2) AS change
FROM p
JOIN m a ON a.period = p.cur
FULL JOIN m b ON b.period = p.prev AND b.subscription_id = a.subscription_id
WHERE b.period = p.prev OR a.period = p.cur
ORDER BY change DESC;
