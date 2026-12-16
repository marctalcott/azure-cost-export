-- Tables loaded from Azure. Every resource id is lower case, so costs, inventory,
-- Advisor and metrics join on it directly.

-- Every resource, as Resource Graph gives it. Replaced on each inventory run.
CREATE TABLE IF NOT EXISTS resources (
    resource_id     VARCHAR,             -- lower case
    id              VARCHAR,             -- as Azure spells it; the metrics API needs this
    name            VARCHAR,
    type            VARCHAR,             -- lower case, such as microsoft.compute/disks
    kind            VARCHAR,
    location        VARCHAR,
    resource_group  VARCHAR,             -- lower case
    subscription_id VARCHAR,             -- lower case
    tenant_id       VARCHAR,
    managed_by      VARCHAR,
    sku             JSON,
    plan            JSON,
    zones           JSON,
    tags            JSON,
    properties      JSON,
    snapshot_at     TIMESTAMP
);

-- Management groups, subscriptions and resource groups. Replaced on each inventory run.
CREATE TABLE IF NOT EXISTS resource_containers (
    id              VARCHAR,             -- lower case
    name            VARCHAR,
    type            VARCHAR,             -- lower case
    location        VARCHAR,
    resource_group  VARCHAR,
    subscription_id VARCHAR,
    tenant_id       VARCHAR,
    tags            JSON,
    properties      JSON,
    snapshot_at     TIMESTAMP
);

-- Every Advisor recommendation, in all categories. Replaced on each inventory run.
CREATE TABLE IF NOT EXISTS advisor_recommendations (
    id              VARCHAR,
    name            VARCHAR,
    subscription_id VARCHAR,
    resource_group  VARCHAR,
    properties      JSON,
    snapshot_at     TIMESTAMP
);

-- Azure Monitor metrics, one row per resource, metric and interval.
CREATE TABLE IF NOT EXISTS metrics (
    resource_id VARCHAR,  -- lower case
    namespace   VARCHAR,
    metric      VARCHAR,
    unit        VARCHAR,
    ts          TIMESTAMP,
    average     DOUBLE,
    minimum     DOUBLE,
    maximum     DOUBLE,
    total       DOUBLE,
    count       DOUBLE
);

-- What each run loaded.
CREATE TABLE IF NOT EXISTS load_log (
    command     VARCHAR,
    started_at  TIMESTAMP,
    finished_at TIMESTAMP,
    detail      VARCHAR
);

-- The subscriptions the desktop app reports on.
CREATE TABLE IF NOT EXISTS selected_subscriptions (
    subscription_id VARCHAR  -- lower case
);
