-- Actual cost per value of one tag, using the tags that apply to resources now: their
-- own, or else their resource group's, or else their subscription's, in any spelling of
-- the key. cost_by_tag.sql uses the tags recorded on the charges instead, which miss tags
-- added since and, unless Cost Management tag inheritance is on, group and subscription
-- tags. Change 'env' to the tag to group by (in lower case).
SELECT c.period,
       coalesce(t.tag_value, '(untagged)') AS env,
       round(sum(c.cost), 2) AS cost
FROM costs c
LEFT JOIN effective_resource_tags t ON t.resource_id = c.resource_id AND t.tag_key = 'env'
WHERE c.metric = 'ActualCost'
GROUP BY ALL
ORDER BY c.period DESC, cost DESC;
