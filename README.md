# azure-cost-export

`azcost` copies what you need to understand Azure spending into one DuckDB file, across
every subscription you can read:

| Table | From | Holds |
|---|---|---|
| `costs` | Cost Management cost details reports | Every charge, per resource, meter and day |
| `resources` | Azure Resource Graph | Every resource, with its SKU, tags and full properties |
| `resource_containers` | Azure Resource Graph | Subscriptions, resource groups and management groups |
| `advisor_recommendations` | Azure Resource Graph | Every Azure Advisor recommendation |
| `metrics` | Azure Monitor | CPU, memory, DTU, RU and storage use, per day |
| `load_log` | `azcost` | What each run loaded |

Every resource id is stored lower case, so the tables join on `resource_id` directly.
The tool only reads from Azure.

## Build

Needs Go 1.26 or later and a C compiler, because DuckDB is compiled in.

```sh
go build -o azcost ./cmd/azcost
```

## Desktop app

`desktop/` is Azure Cost Explorer, an Electron app over the same engine. It walks you
through signing in (your `az login`, or a browser sign-in with MFA), choosing a directory and
subscriptions, and where costs come from (a billing account, or each subscription). Then it
loads the data and shows five reports:

| Report | Shows |
|---|---|
| Overview | Savings found, spend by month, service and subscription, and the biggest changes |
| Rightsizing | Resources with costs whose CPU (or DTU) peak stayed under 40% and memory under 60%, or Cosmos DB under 30% of its throughput, with an estimated saving |
| Idle resources | Unattached disks and NICs, orphaned public IPs, stopped VMs, empty plans, unused load balancers, old snapshots |
| Reservations and savings plans | Advisor's commitment recommendations, coverage by service, and what runs every day at pay-as-you-go prices |
| Advisor | Every Advisor cost recommendation |

Every table exports to CSV and links to the resource in the Azure portal.

```sh
cd desktop
npm install
npm start          # builds the Go engine into desktop/bin, then opens the app
```

The app keeps its database and settings in its user data folder
(`~/Library/Application Support/Azure Cost Explorer/workspace` on a Mac). Open that
`azcost.duckdb` with `azcost sql` to query it yourself, while the app is closed.
The engine runs as `azcost serve`, an HTTP API on 127.0.0.1 that needs a random token
per launch.

## Sign in and permissions

`azcost` signs in the way the Azure CLI and SDKs do: from `az login`, a managed identity,
or a service principal in `AZURE_CLIENT_ID`, `AZURE_TENANT_ID` and `AZURE_CLIENT_SECRET`.
For a scheduled run, use a service principal or managed identity with:

| For | Role | Where |
|---|---|---|
| Costs | EA: Enterprise Administrator (read only). MCA: Billing account reader or Billing profile reader | The billing account or profile |
| Inventory, Advisor, metrics | Reader (includes Monitoring Reader) | The tenant root management group, or each management group to cover |

## Run

```sh
# Everything: inventory, last month and this month of costs, 30 days of metrics.
./azcost all -scope /providers/Microsoft.Billing/billingAccounts/1234567

# Or one step at a time.
./azcost inventory
./azcost costs -scope /providers/Microsoft.Billing/billingAccounts/1234567 -from 2026-01 -to 2026-11
./azcost metrics -days 30
```

The scope decides whose costs are read:

| Billing | Scope |
|---|---|
| EA enrollment | `/providers/Microsoft.Billing/billingAccounts/{enrollmentNumber}` |
| MCA billing account | `/providers/Microsoft.Billing/billingAccounts/{billingAccountId}` |
| MCA billing profile | `/providers/Microsoft.Billing/billingAccounts/{billingAccountId}/billingProfiles/{billingProfileId}` |
| Management group | `/providers/Microsoft.Management/managementGroups/{id}` |
| One subscription | `/subscriptions/{id}` |

`az billing account list -o table` shows your billing account ids. Set `AZCOST_SCOPE`,
`AZCOST_DB` and `AZCOST_DATA` to avoid repeating the flags.

What each step does:

- **costs** asks Cost Management for one report per month and downloads it. A month that
  is loaded again replaces the earlier copy, so running every day keeps the current month
  up to date. `-metric AmortizedCost` loads amortized cost as well (reservations spread over
  their term); the two are kept apart in the `metric` column, so never sum them together.
  Cost data goes back 13 months.
- **inventory** takes a snapshot of every resource, subscription, resource group and Advisor
  recommendation, replacing the last one. `-subscriptions` or `-management-groups` narrows
  it.
- **metrics** reads utilization for the resource types that usually cost the most: VMs,
  scale sets, AKS, App Service plans, SQL, PostgreSQL, MySQL, Redis, Cosmos DB and storage.
  It needs an inventory first. `-metric-specs specs.json` replaces the list. Azure keeps 93
  days of metrics.

Throttling is handled: every request honors Azure's retry headers, and Resource Graph
paging waits out the per-user quota.

### Scheduling

Run `azcost all` once a day, such as from cron, a container job or a pipeline. Costs for
a day settle over about 72 hours, and a month's invoice closes a few days after the month
ends, which the default (last month and this month) covers.

### Cost files you already have

If your organization already runs a scheduled Cost Management export to storage, or the
reports grow too large to generate on demand, download the files and load them:

```sh
azcopy copy 'https://acct.blob.core.windows.net/exports/...' ./exports --recursive
./azcost import-costs -period 2026-11 ./exports/2026-11/*.csv
```

CSV, gzipped CSV and Parquet all work, in the EA, MCA or FOCUS column layout.

## Query

```sh
./azcost sql -f queries/top_resources.sql
./azcost sql "SELECT * FROM waste_with_cost LIMIT 20"
./azcost sql -csv -f queries/cost_by_subscription.sql > by-sub.csv
```

Any DuckDB client also works, such as the `duckdb` CLI, DBeaver, Python or the DuckDB ODBC
driver for Excel and Power BI. Close other connections before a run: DuckDB allows one
writer at a time.

### Views

| View | Shows |
|---|---|
| `resource_overview` | Every resource with its subscription, management group, SKU and last 30 days of cost |
| `waste_with_cost` | Probably-unused resources (unattached disks, orphaned IPs and NICs, stopped VMs, empty App Service plans, idle load balancers, old snapshots) with their cost |
| `advisor_cost` | Advisor's cost recommendations with estimated annual savings |
| `metrics_summary` | Average and peak of each metric, per resource |
| `effective_resource_tags` | One row per resource and tag key: the resource's own value, or else its resource group's, or else its subscription's. Safe to join to `costs` |
| `resource_tags` | Every tag that applies to each resource, with `source` saying where it is set (`resource`, `resource_group`, `subscription`) |
| `tags_by_scope` | One row per place a tag is set, for auditing tags |
| `cost_by_resource_month` | Actual cost per resource and month |
| `resource_cost_30d` | Actual cost per resource over the last 30 days loaded |
| `subscriptions`, `resource_groups` | Names, states and management groups |

Tag keys are compared in lower case (`tag_key`), because Azure treats `Env`, `env` and
`ENV` as one tag; `tag_key_as_set` keeps the spelling used. Cost rows also carry the tags
recorded on each charge in `costs.tags`. Those miss tags added since, and include resource
group and subscription tags only if Cost Management tag inheritance is on.

### Example queries

`queries/` has ready-made ones: cost by subscription, service or tag; month-over-month
change; top resources; waste; Advisor savings; underused resources; cost from deleted
resources; and, for tags, how widely each key is used and which keys are spelled more than
one way.

## The costs table

Cost files differ by agreement: EA, MCA and FOCUS name the same thing differently
(`CostInBillingCurrency`, `costInBillingCurrency`, `BilledCost`). Each month is kept as
Parquet under `data/costs/`, with every column exactly as Azure sent it. The `costs` table
is rebuilt from all of them with one set of columns:

`date`, `period`, `metric`, `billing_account_id`, `billing_profile_id`, `invoice_section`,
`subscription_id`, `subscription_name`, `resource_group`, `resource_id`, `resource_name`,
`resource_type`, `location`, `meter_category`, `meter_subcategory`, `meter_name`,
`meter_id`, `product`, `service`, `unit`, `quantity`, `cost` (billing currency),
`cost_usd`, `payg_cost`, `unit_price`, `currency`, `charge_type`, `pricing_model`,
`reservation_name`, `benefit_name`, `frequency`, `publisher_type`, `cost_center`, `tags`
(JSON).

The column mapping is in `internal/store/costs.go`. To reach a column it leaves out, add
it there and run `azcost rebuild`, which rereads the kept files without downloading
anything. The raw files can also be queried directly:

```sql
SELECT * FROM read_parquet('data/costs/*/*/*/*.parquet', union_by_name = true, hive_partitioning = true) LIMIT 10;
```

## Files

| Path | Holds |
|---|---|
| `azcost.duckdb` | The database |
| `data/costs/scope=…/metric=…/period=…/` | Each month's cost files, as Parquet. Keep these: they rebuild `costs` |
| `data/raw/` | The last inventory and metrics responses, as JSON lines |

## Development

```sh
go test ./...
```

The tests run against a fake Azure, and against cost files in each of the EA, MCA and FOCUS
layouts.
