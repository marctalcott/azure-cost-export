-- Views for analysis. They are built into the program and recreated every time it opens
-- the database, so after editing this file, rebuild and run any command.

CREATE OR REPLACE VIEW subscriptions AS
SELECT
    subscription_id,
    name,
    json_extract_string(properties, '$.state') AS state,
    json_extract_string(properties, '$.managementGroupAncestorsChain[0].displayName') AS management_group,
    tenant_id,
    tags
FROM resource_containers
WHERE type = 'microsoft.resources/subscriptions';

CREATE OR REPLACE VIEW resource_groups AS
SELECT subscription_id, lower(name) AS resource_group, location, tags
FROM resource_containers
WHERE type = 'microsoft.resources/subscriptions/resourcegroups';

-- Actual cost per resource and month. Use the costs table itself for AmortizedCost.
CREATE OR REPLACE VIEW cost_by_resource_month AS
SELECT
    period,
    subscription_id,
    any_value(subscription_name) AS subscription_name,
    resource_group,
    resource_id,
    any_value(resource_type) AS resource_type,
    currency,
    sum(cost) AS cost
FROM costs
WHERE metric = 'ActualCost'
GROUP BY period, subscription_id, resource_group, resource_id, currency;

-- Actual cost per resource over the 30 days up to the last day loaded.
CREATE OR REPLACE VIEW resource_cost_30d AS
WITH last AS (SELECT max(date) AS d FROM costs WHERE metric = 'ActualCost')
SELECT resource_id, currency, sum(cost) AS cost_30d
FROM costs, last
WHERE metric = 'ActualCost' AND date > last.d - INTERVAL 30 DAY
GROUP BY resource_id, currency;

-- Every resource with its subscription, management group and last 30 days of cost.
CREATE OR REPLACE VIEW resource_overview AS
SELECT
    r.resource_id,
    r.name,
    r.type,
    r.location,
    r.resource_group,
    r.subscription_id,
    s.name AS subscription_name,
    s.management_group,
    json_extract_string(r.sku, '$.name') AS sku_name,
    r.tags,
    c.cost_30d,
    c.currency
FROM resources r
LEFT JOIN subscriptions s USING (subscription_id)
LEFT JOIN resource_cost_30d c USING (resource_id);

-- Tags, in three views. Azure treats tag keys as case-insensitive, so Env, env and ENV
-- are one tag: tag_key is lower case, for grouping and joining, and tag_key_as_set keeps
-- the spelling used.

-- One row per place a tag is set: on a resource, a resource group or a subscription.
CREATE OR REPLACE VIEW tags_by_scope AS
SELECT
    scope,
    scope_id,
    subscription_id,
    resource_group,
    name,
    lower(trim(tag.key)) AS tag_key,
    tag.key AS tag_key_as_set,
    tag.value AS tag_value
FROM (
    SELECT 'resource' AS scope, resource_id AS scope_id, subscription_id, resource_group, name,
           unnest(map_entries(TRY_CAST(tags AS MAP(VARCHAR, VARCHAR)))) AS tag
    FROM resources
    WHERE tags IS NOT NULL
    UNION ALL
    SELECT CASE type WHEN 'microsoft.resources/subscriptions' THEN 'subscription' ELSE 'resource_group' END,
           id, subscription_id,
           CASE WHEN type = 'microsoft.resources/subscriptions/resourcegroups' THEN lower(name) END,
           name,
           unnest(map_entries(TRY_CAST(tags AS MAP(VARCHAR, VARCHAR))))
    FROM resource_containers
    WHERE tags IS NOT NULL
      AND type IN ('microsoft.resources/subscriptions', 'microsoft.resources/subscriptions/resourcegroups')
);

-- One row per resource and every tag that applies to it: its own, its resource group's
-- and its subscription's, with source saying which. A key can appear more than once for a
-- resource (set at several levels, or in two spellings), so use effective_resource_tags
-- to join to costs.
CREATE OR REPLACE VIEW resource_tags AS
WITH r AS (
    SELECT resource_id, subscription_id, resource_group, name, type,
           '/subscriptions/' || subscription_id AS subscription_scope,
           '/subscriptions/' || subscription_id || '/resourcegroups/' || resource_group AS group_scope
    FROM resources
)
SELECT r.resource_id, r.subscription_id, r.resource_group, r.name, r.type,
       t.scope AS source, t.tag_key, t.tag_key_as_set, t.tag_value
FROM r JOIN tags_by_scope t ON t.scope = 'resource' AND t.scope_id = r.resource_id
UNION ALL
SELECT r.resource_id, r.subscription_id, r.resource_group, r.name, r.type,
       t.scope, t.tag_key, t.tag_key_as_set, t.tag_value
FROM r JOIN tags_by_scope t ON t.scope = 'resource_group' AND t.scope_id = r.group_scope
UNION ALL
SELECT r.resource_id, r.subscription_id, r.resource_group, r.name, r.type,
       t.scope, t.tag_key, t.tag_key_as_set, t.tag_value
FROM r JOIN tags_by_scope t ON t.scope = 'subscription' AND t.scope_id = r.subscription_scope;

-- One row per resource and tag key: the value set closest to the resource (the resource,
-- then its resource group, then its subscription). Safe to join to costs.
CREATE OR REPLACE VIEW effective_resource_tags AS
SELECT resource_id, subscription_id, resource_group, name, type, tag_key, tag_value,
       source, tag_key_as_set
FROM resource_tags
QUALIFY row_number() OVER (
    PARTITION BY resource_id, tag_key
    ORDER BY CASE source WHEN 'resource' THEN 1 WHEN 'resource_group' THEN 2 ELSE 3 END, tag_key_as_set
) = 1;

-- Network interfaces attached to nothing.
CREATE OR REPLACE VIEW unattached_nics AS
SELECT *
FROM resources
WHERE type = 'microsoft.network/networkinterfaces'
  AND json_extract_string(properties, '$.virtualMachine.id') IS NULL
  AND json_extract_string(properties, '$.privateEndpoint.id') IS NULL
  AND json_extract_string(properties, '$.privateLinkService.id') IS NULL;

-- Resources that are probably paid for and unused. Each is a lead to check, not proof.
CREATE OR REPLACE VIEW waste_findings AS
SELECT 'Unattached disk' AS finding, resource_id, subscription_id, resource_group, name, type,
       coalesce(json_extract_string(sku, '$.name'), '?') || ', ' ||
       coalesce(json_extract_string(properties, '$.diskSizeGB'), '?') || ' GB' AS detail
FROM resources
WHERE type = 'microsoft.compute/disks'
  AND json_extract_string(properties, '$.diskState') = 'Unattached'
UNION ALL
SELECT 'Public IP not attached', resource_id, subscription_id, resource_group, name, type,
       coalesce(json_extract_string(sku, '$.name'), '?') || ' ' ||
       coalesce(json_extract_string(properties, '$.ipAddress'), '')
FROM resources
WHERE type = 'microsoft.network/publicipaddresses'
  AND json_extract_string(properties, '$.ipConfiguration.id') IS NULL
  AND json_extract_string(properties, '$.natGateway.id') IS NULL
UNION ALL
-- A public IP whose only use is a network interface that is itself unused, as is left
-- behind when a VM is deleted without its network resources.
SELECT 'Public IP on an unattached network interface', ip.resource_id, ip.subscription_id, ip.resource_group, ip.name, ip.type,
       coalesce(json_extract_string(ip.sku, '$.name'), '?') || ' ' ||
       coalesce(json_extract_string(ip.properties, '$.ipAddress'), '') || ', on ' || nic.name
FROM resources ip
JOIN unattached_nics nic
  ON starts_with(lower(json_extract_string(ip.properties, '$.ipConfiguration.id')), nic.resource_id || '/')
WHERE ip.type = 'microsoft.network/publicipaddresses'
UNION ALL
SELECT 'Network interface not attached', resource_id, subscription_id, resource_group, name, type,
       CASE WHEN json_extract_string(properties, '$.ipConfigurations[0].properties.publicIPAddress.id') IS NOT NULL
            THEN 'holds a public IP, which is billed' ELSE '' END
FROM unattached_nics
UNION ALL
SELECT 'VM stopped but not deallocated', resource_id, subscription_id, resource_group, name, type,
       'still billed for compute: deallocate it'
FROM resources
WHERE type = 'microsoft.compute/virtualmachines'
  AND json_extract_string(properties, '$.extended.instanceView.powerState.code') = 'PowerState/stopped'
UNION ALL
SELECT 'VM deallocated', resource_id, subscription_id, resource_group, name, type,
       'disks and IPs still billed'
FROM resources
WHERE type = 'microsoft.compute/virtualmachines'
  AND json_extract_string(properties, '$.extended.instanceView.powerState.code') = 'PowerState/deallocated'
UNION ALL
SELECT 'App Service plan with no apps', resource_id, subscription_id, resource_group, name, type,
       coalesce(json_extract_string(sku, '$.name'), '?')
FROM resources
WHERE type = 'microsoft.web/serverfarms'
  AND TRY_CAST(json_extract_string(properties, '$.numberOfSites') AS INTEGER) = 0
  AND coalesce(json_extract_string(sku, '$.tier'), '') NOT IN ('Free', 'Shared')
UNION ALL
SELECT 'Standard load balancer with no backend pool', resource_id, subscription_id, resource_group, name, type, ''
FROM resources
WHERE type = 'microsoft.network/loadbalancers'
  AND json_extract_string(sku, '$.name') = 'Standard'
  AND coalesce(json_array_length(json_extract(properties, '$.backendAddressPools')), 0) = 0
UNION ALL
SELECT 'Snapshot older than 90 days', resource_id, subscription_id, resource_group, name, type,
       coalesce(json_extract_string(properties, '$.diskSizeGB'), '?') || ' GB, taken ' ||
       left(json_extract_string(properties, '$.timeCreated'), 10)
FROM resources
WHERE type = 'microsoft.compute/snapshots'
  AND TRY_CAST(left(json_extract_string(properties, '$.timeCreated'), 19) AS TIMESTAMP)
      < current_date - INTERVAL 90 DAY;

-- The findings with what each cost in the last 30 days, most expensive first.
CREATE OR REPLACE VIEW waste_with_cost AS
SELECT w.*, s.name AS subscription_name, c.cost_30d, c.currency
FROM waste_findings w
LEFT JOIN subscriptions s USING (subscription_id)
LEFT JOIN resource_cost_30d c USING (resource_id)
ORDER BY c.cost_30d DESC NULLS LAST;

-- Advisor's cost recommendations, with the savings it estimates.
CREATE OR REPLACE VIEW advisor_cost AS
SELECT
    a.id,
    a.subscription_id,
    a.resource_group,
    lower(json_extract_string(a.properties, '$.resourceMetadata.resourceId')) AS resource_id,
    json_extract_string(a.properties, '$.impactedField') AS impacted_type,
    json_extract_string(a.properties, '$.impactedValue') AS impacted_name,
    json_extract_string(a.properties, '$.impact') AS impact,
    json_extract_string(a.properties, '$.shortDescription.problem') AS problem,
    json_extract_string(a.properties, '$.shortDescription.solution') AS solution,
    TRY_CAST(json_extract_string(a.properties, '$.extendedProperties.annualSavingsAmount') AS DOUBLE) AS annual_savings,
    json_extract_string(a.properties, '$.extendedProperties.savingsCurrency') AS savings_currency,
    json_extract_string(a.properties, '$.recommendationTypeId') AS recommendation_type_id,
    TRY_CAST(left(json_extract_string(a.properties, '$.lastUpdated'), 19) AS TIMESTAMP) AS last_updated,
    a.properties
FROM advisor_recommendations a
WHERE json_extract_string(a.properties, '$.category') = 'Cost';

-- One row per resource and metric over everything loaded.
CREATE OR REPLACE VIEW metrics_summary AS
SELECT
    m.resource_id,
    any_value(r.name) AS name,
    any_value(r.type) AS type,
    m.metric,
    any_value(m.unit) AS unit,
    count(*) AS points,
    min(m.ts) AS first_ts,
    max(m.ts) AS last_ts,
    avg(m.average) AS avg_of_average,
    max(m.maximum) AS peak,
    sum(m.total) AS total
FROM metrics m
LEFT JOIN resources r USING (resource_id)
GROUP BY m.resource_id, m.metric;

-- Utilization per resource, from every metric loaded: CPU (or DTU) and memory as
-- percentages, and Cosmos DB's normalized RU use. Each peak is the highest of the
-- per-interval maximums.
CREATE OR REPLACE VIEW resource_utilization AS
SELECT
    resource_id,
    max(points) AS points,
    max(avg_of_average) FILTER (WHERE metric IN ('Percentage CPU', 'cpu_percent', 'dtu_consumption_percent',
        'CpuPercentage', 'percentProcessorTime', 'serverLoad', 'node_cpu_usage_percentage')) AS cpu_avg,
    max(peak) FILTER (WHERE metric IN ('Percentage CPU', 'cpu_percent', 'dtu_consumption_percent',
        'CpuPercentage', 'percentProcessorTime', 'serverLoad', 'node_cpu_usage_percentage')) AS cpu_peak,
    max(avg_of_average) FILTER (WHERE metric IN ('MemoryPercentage', 'memory_percent',
        'usedmemorypercentage', 'node_memory_working_set_percentage')) AS memory_avg,
    max(peak) FILTER (WHERE metric IN ('MemoryPercentage', 'memory_percent',
        'usedmemorypercentage', 'node_memory_working_set_percentage')) AS memory_peak,
    max(peak) FILTER (WHERE metric = 'NormalizedRUConsumption') AS ru_peak
FROM metrics_summary
GROUP BY resource_id;

-- Resources that cost money and stayed lightly used: CPU (or DTU) never above 40% and
-- memory never above 60%, or Cosmos DB RU use never above 30%, over at least a week of
-- metrics. An AKS node pool takes its memory from its cluster. The saving assumes the
-- next size down costs about half, which holds for most VM, database and plan sizes;
-- treat it as an estimate.
CREATE OR REPLACE VIEW rightsizing_candidates AS
WITH aks AS (
    SELECT r.resource_id AS pool_id, u.memory_avg, u.memory_peak
    FROM resources r
    JOIN resources c
      ON c.type = 'microsoft.containerservice/managedclusters'
     AND lower(c.name) = lower(json_extract_string(r.tags, '$."aks-managed-cluster-name"'))
     AND c.resource_group = lower(json_extract_string(r.tags, '$."aks-managed-cluster-rg"'))
    JOIN resource_utilization u ON u.resource_id = c.resource_id
    WHERE r.type = 'microsoft.compute/virtualmachinescalesets'
),
x AS (
    SELECT o.resource_id, o.name, o.type, o.subscription_id, o.subscription_name, o.resource_group,
           o.location, o.sku_name, o.cost_30d, o.currency, u.points, u.cpu_avg, u.cpu_peak,
           coalesce(u.memory_avg, aks.memory_avg) AS memory_avg,
           coalesce(u.memory_peak, aks.memory_peak) AS memory_peak,
           u.ru_peak,
           aks.pool_id IS NOT NULL AS aks_node_pool
    FROM resource_overview o
    JOIN resource_utilization u USING (resource_id)
    LEFT JOIN aks ON aks.pool_id = o.resource_id
    WHERE o.cost_30d > 0
      AND u.points >= 7
      AND o.type <> 'microsoft.containerservice/managedclusters'
)
SELECT
    *,
    CASE
        WHEN type = 'microsoft.documentdb/databaseaccounts' THEN CASE WHEN ru_peak < 15 THEN 'High' ELSE 'Medium' END
        WHEN cpu_peak < 20 AND coalesce(memory_peak, 0) < 50 THEN 'High'
        ELSE 'Medium'
    END AS confidence,
    CASE type
        WHEN 'microsoft.compute/virtualmachines' THEN 'Move to a smaller VM size'
        WHEN 'microsoft.compute/virtualmachinescalesets' THEN
            CASE WHEN aks_node_pool THEN 'Use fewer or smaller nodes in this AKS node pool'
                 ELSE 'Use fewer or smaller instances' END
        WHEN 'microsoft.sql/servers/databases' THEN
            CASE WHEN sku_name = 'Basic' THEN 'Already the lowest DTU tier: try serverless with auto-pause, or delete it if unused'
                 ELSE 'Move to a lower service tier' END
        WHEN 'microsoft.sql/servers/elasticpools' THEN 'Lower the pool''s DTUs or vCores'
        WHEN 'microsoft.web/serverfarms' THEN 'Move to a smaller plan or fewer instances'
        WHEN 'microsoft.dbforpostgresql/flexibleservers' THEN 'Move to a smaller compute size'
        WHEN 'microsoft.dbformysql/flexibleservers' THEN 'Move to a smaller compute size'
        WHEN 'microsoft.cache/redis' THEN 'Move to a smaller cache size'
        WHEN 'microsoft.documentdb/databaseaccounts' THEN 'Lower provisioned throughput, or use autoscale or serverless'
        ELSE 'Scale down'
    END AS recommendation,
    CASE
        WHEN type IN ('microsoft.compute/virtualmachines')
             OR (type = 'microsoft.compute/virtualmachinescalesets' AND NOT aks_node_pool)
        THEN 'Memory use is not measured as a percentage for VMs: check it before resizing'
    END AS caveat,
    round(cost_30d * 0.5, 2) AS est_monthly_savings
FROM x
WHERE CASE
    WHEN type = 'microsoft.documentdb/databaseaccounts' THEN ru_peak < 30
    ELSE cpu_peak < 40 AND coalesce(memory_peak, 0) < 60
END;

-- Advisor's reservation and savings plan recommendations. Recommendations for the same
-- spend are alternatives (a 1-year or a 3-year term, a reservation or a savings plan),
-- so their savings do not add up.
CREATE OR REPLACE VIEW commitment_recommendations AS
WITH a AS (
    SELECT *, json_extract(properties, '$.extendedProperties') AS ep FROM advisor_cost
)
SELECT
    a.id,
    a.subscription_id,
    s.name AS subscription_name,
    CASE WHEN json_extract_string(ep, '$.recommendationSubCategory') ILIKE '%savings%'
              OR a.problem ILIKE '%savings plan%' THEN 'Savings plan' ELSE 'Reservation' END AS kind,
    coalesce(json_extract_string(ep, '$.displaySKU'), json_extract_string(ep, '$.vmSize'),
             json_extract_string(ep, '$.sku')) AS sku,
    json_extract_string(ep, '$.reservedResourceType') AS reserved_resource_type,
    coalesce(json_extract_string(ep, '$.region'), json_extract_string(ep, '$.location')) AS region,
    CASE json_extract_string(ep, '$.term') WHEN 'P1Y' THEN '1 year' WHEN 'P3Y' THEN '3 years'
         ELSE json_extract_string(ep, '$.term') END AS term,
    TRY_CAST(json_extract_string(ep, '$.displayQty') AS DOUBLE) AS quantity,
    TRY_CAST(json_extract_string(ep, '$.commitment') AS DOUBLE) AS hourly_commitment,
    json_extract_string(ep, '$.scope') AS benefit_scope,
    TRY_CAST(json_extract_string(ep, '$.lookbackPeriod') AS INTEGER) AS lookback_days,
    a.annual_savings,
    a.savings_currency,
    a.problem,
    a.solution
FROM a
LEFT JOIN subscriptions s USING (subscription_id)
WHERE json_extract_string(ep, '$.term') IS NOT NULL;
