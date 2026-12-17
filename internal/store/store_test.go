package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// open makes an empty database that is deleted when the test ends.
func open(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(context.Background(), filepath.Join(dir, "test.duckdb"), filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// writeFile creates a temporary file with the given content and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// An EA cost details file: MM/DD/YYYY dates, PascalCase headers, tags without braces.
const eaCSV = "\ufeffBillingAccountId,Date,SubscriptionId,SubscriptionName,ResourceGroup,ResourceId,ResourceLocation,MeterCategory,MeterName,Quantity,CostInBillingCurrency,BillingCurrency,ChargeType,Tags\n" +
	`1234567,11/01/2026,AAAA-1111,Prod,RG-ONE,/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/disks/Disk1,EastUS,Storage,P4 LRS Disk,1,5.28,USD,Usage,"""env"": ""prod"",""team"": ""a"""` + "\n" +
	`1234567,11/02/2026,AAAA-1111,Prod,RG-ONE,/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Sql/servers/s1/databases/d1,EastUS,SQL Database,S0 DTUs,1,14.52,USD,Usage,` + "\n"

// An MCA cost details file: camelCase headers, ISO dates, JSON tags.
const mcaCSV = `billingAccountId,date,subscriptionId,subscriptionName,resourceGroupName,ResourceId,resourceLocation,meterCategory,meterName,quantity,costInBillingCurrency,billingCurrency,chargeType,tags,paygCostInBillingCurrency
x:y_2019-05-31,2026-11-03,bbbb-2222,Dev,rg-two,/subscriptions/bbbb-2222/resourceGroups/rg-two/providers/Microsoft.Network/publicIPAddresses/ip1,eastus,Virtual Network,Standard IPv4 Static Public IP,24,0.12,USD,Usage,"{""env"":""dev""}",0.12
`

// A FOCUS export.
const focusCSV = `BilledCost,EffectiveCost,BillingCurrency,ChargeCategory,ChargePeriodStart,ConsumedQuantity,ResourceId,SubAccountId,SubAccountName,x_ResourceGroupName,x_SkuMeterCategory,Tags
3.60,3.60,USD,Usage,2026-11-04T00:00:00Z,24,/subscriptions/cccc-3333/resourceGroups/rg-3/providers/Microsoft.Web/serverFarms/plan1,cccc-3333,Shared,rg-3,Azure App Service,{}
`

// Checks that Azure's three cost file formats end up in the same columns.
func TestCostsFromDifferentFormats(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if _, err := s.ImportCostFiles(ctx, "test", "ActualCost", "2026-11", []string{
		writeFile(t, "ea.csv", eaCSV), writeFile(t, "mca.csv", mcaCSV),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportCostFiles(ctx, "test", "ActualCost", "2026-10", []string{writeFile(t, "focus.csv", focusCSV)}); err != nil {
		t.Fatal(err)
	}
	n, err := s.RebuildCosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("rows = %d, want 4", n)
	}

	type row struct {
		period, date, sub, rg, rid, rtype, rname, meter, currency string
		cost                                                      float64
		tags                                                      string
	}
	rows, err := s.DB().QueryContext(ctx, `SELECT period, strftime(date, '%Y-%m-%d'), subscription_id, resource_group,
		resource_id, resource_type, resource_name, coalesce(meter_category, ''), currency, cost, coalesce(tags::VARCHAR, '')
		FROM costs ORDER BY date`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.period, &r.date, &r.sub, &r.rg, &r.rid, &r.rtype, &r.rname, &r.meter, &r.currency, &r.cost, &r.tags); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := []row{
		{"2026-11", "2026-11-01", "aaaa-1111", "rg-one", "/subscriptions/aaaa-1111/resourcegroups/rg-one/providers/microsoft.compute/disks/disk1",
			"microsoft.compute/disks", "disk1", "Storage", "USD", 5.28, `{"env": "prod","team": "a"}`},
		{"2026-11", "2026-11-02", "aaaa-1111", "rg-one", "/subscriptions/aaaa-1111/resourcegroups/rg-one/providers/microsoft.sql/servers/s1/databases/d1",
			"microsoft.sql/servers/databases", "d1", "SQL Database", "USD", 14.52, ""},
		{"2026-11", "2026-11-03", "bbbb-2222", "rg-two", "/subscriptions/bbbb-2222/resourcegroups/rg-two/providers/microsoft.network/publicipaddresses/ip1",
			"microsoft.network/publicipaddresses", "ip1", "Virtual Network", "USD", 0.12, `{"env":"dev"}`},
		{"2026-10", "2026-11-04", "cccc-3333", "rg-3", "/subscriptions/cccc-3333/resourcegroups/rg-3/providers/microsoft.web/serverfarms/plan1",
			"microsoft.web/serverfarms", "plan1", "Azure App Service", "USD", 3.60, `{}`},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if math.Abs(g.cost-w.cost) > 1e-9 {
			t.Errorf("row %d cost = %v, want %v", i, g.cost, w.cost)
		}
		g.cost, w.cost = 0, 0
		if g != w {
			t.Errorf("row %d:\n got %+v\nwant %+v", i, g, w)
		}
	}
}

// Checks that loading a month again replaces it, so costs are not counted twice.
func TestImportReplacesPeriod(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	for range 2 {
		if _, err := s.ImportCostFiles(ctx, "test", "ActualCost", "2026-11", []string{writeFile(t, "ea.csv", eaCSV)}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.RebuildCosts(ctx); err != nil || n != 2 {
		t.Fatalf("rows = %d, %v; want 2: importing a period again replaces it", n, err)
	}
	// No files means no data for the period.
	if _, err := s.ImportCostFiles(ctx, "test", "ActualCost", "2026-11", nil); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RebuildCosts(ctx); err != nil || n != 0 {
		t.Fatalf("rows = %d, %v; want 0", n, err)
	}
}

// Checks that a month must look like YYYY-MM, as it becomes part of a folder name.
func TestImportRejectsBadPeriod(t *testing.T) {
	s := open(t)
	if _, err := s.ImportCostFiles(context.Background(), "test", "ActualCost", "../x", []string{"a.csv"}); err == nil {
		t.Fatal("want an error for a period that is not YYYY-MM")
	}
}

// writeRows writes JSON rows to a file, ready to load into a table.
func writeRows(t *testing.T, s *Store, name string, rows ...string) *NDJSONWriter {
	t.Helper()
	w, err := s.CreateRaw(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if !json.Valid([]byte(r)) {
			t.Fatalf("bad test row: %s", r)
		}
		if err := w.WriteRaw(json.RawMessage(r)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w
}

// Checks that idle resources are found and matched with their costs, and that only
// Advisor's cost recommendations are reported.
func TestInventoryWasteAndCostJoin(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Now()

	subs := writeRows(t, s, "c.ndjson",
		`{"id":"/subscriptions/AAAA-1111","name":"Prod","type":"microsoft.resources/subscriptions","subscriptionId":"AAAA-1111","properties":{"state":"Enabled","managementGroupAncestorsChain":[{"displayName":"Platform","name":"platform"}]}}`)
	if _, err := s.ReplaceContainers(ctx, subs, now); err != nil {
		t.Fatal(err)
	}
	res := writeRows(t, s, "r.ndjson",
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/disks/Disk1","name":"Disk1","type":"microsoft.compute/disks","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","sku":{"name":"Premium_LRS"},"properties":{"diskState":"Unattached","diskSizeGB":30}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/disks/Disk2","name":"Disk2","type":"microsoft.compute/disks","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","properties":{"diskState":"Attached"}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Network/networkInterfaces/nic1","name":"nic1","type":"microsoft.network/networkinterfaces","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","properties":{"virtualMachine":null,"ipConfigurations":[{"properties":{"publicIPAddress":{"id":"/x/ip1"}}}]}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Network/publicIPAddresses/ip1","name":"ip1","type":"microsoft.network/publicipaddresses","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","properties":{"ipConfiguration":{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Network/networkInterfaces/nic1/ipConfigurations/c1"}}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Network/publicIPAddresses/ip2","name":"ip2","type":"microsoft.network/publicipaddresses","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","sku":{"name":"Standard"},"properties":{"ipAddress":"1.2.3.4"}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Network/publicIPAddresses/ip3","name":"ip3","type":"microsoft.network/publicipaddresses","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","properties":{"ipConfiguration":{"id":"/x/cfg"}}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/virtualMachines/vm1","name":"vm1","type":"microsoft.compute/virtualmachines","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","properties":{"extended":{"instanceView":{"powerState":{"code":"PowerState/stopped"}}}}}`,
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Web/serverFarms/plan1","name":"plan1","type":"microsoft.web/serverfarms","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","sku":{"name":"P1v3","tier":"PremiumV3"},"properties":{"numberOfSites":0}}`,
		// The same resource twice, as paging can return, is loaded once.
		`{"id":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Web/serverFarms/PLAN1","name":"plan1","type":"microsoft.web/serverfarms","location":"eastus","resourceGroup":"RG-ONE","subscriptionId":"AAAA-1111","sku":{"name":"P1v3","tier":"PremiumV3"},"properties":{"numberOfSites":0}}`,
	)
	if n, err := s.ReplaceResources(ctx, res, now); err != nil || n != 8 {
		t.Fatalf("resources loaded = %d, %v; want 8", n, err)
	}
	adv := writeRows(t, s, "a.ndjson",
		`{"id":"/subscriptions/aaaa-1111/providers/Microsoft.Advisor/recommendations/r1","name":"r1","subscriptionId":"aaaa-1111","properties":{"category":"Cost","impact":"High","shortDescription":{"problem":"Right-size","solution":"Resize"},"resourceMetadata":{"resourceId":"/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/virtualMachines/vm1"},"extendedProperties":{"annualSavingsAmount":"420.5","savingsCurrency":"USD"}}}`,
		`{"id":"/subscriptions/aaaa-1111/providers/Microsoft.Advisor/recommendations/r2","name":"r2","subscriptionId":"aaaa-1111","properties":{"category":"Security"}}`,
	)
	if _, err := s.ReplaceAdvisor(ctx, adv, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportCostFiles(ctx, "test", "ActualCost", "2026-11", []string{writeFile(t, "ea.csv", eaCSV)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RebuildCosts(ctx); err != nil {
		t.Fatal(err)
	}

	rows, err := s.DB().QueryContext(ctx, `SELECT finding, name, coalesce(subscription_name, ''), coalesce(cost_30d, 0) FROM waste_with_cost ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	var diskCost float64
	for rows.Next() {
		var finding, name, sub string
		var cost float64
		if err := rows.Scan(&finding, &name, &sub, &cost); err != nil {
			t.Fatal(err)
		}
		got[name] = finding
		if name == "Disk1" {
			diskCost = cost
			if sub != "Prod" {
				t.Errorf("Disk1 subscription = %q, want Prod", sub)
			}
		}
	}
	want := map[string]string{
		"Disk1": "Unattached disk",
		"nic1":  "Network interface not attached",
		"ip1":   "Public IP on an unattached network interface",
		"ip2":   "Public IP not attached",
		"vm1":   "VM stopped but not deallocated",
		"plan1": "App Service plan with no apps",
	}
	if len(got) != len(want) {
		t.Errorf("findings = %v, want %v", got, want)
	}
	for name, f := range want {
		if got[name] != f {
			t.Errorf("%s: finding %q, want %q", name, got[name], f)
		}
	}
	if math.Abs(diskCost-5.28) > 1e-9 {
		t.Errorf("Disk1 cost_30d = %v, want 5.28 joined from costs", diskCost)
	}

	var savings float64
	var rid string
	if err := s.DB().QueryRowContext(ctx, "SELECT annual_savings, resource_id FROM advisor_cost").Scan(&savings, &rid); err != nil {
		t.Fatal(err)
	}
	if savings != 420.5 || rid != "/subscriptions/aaaa-1111/resourcegroups/rg-one/providers/microsoft.compute/virtualmachines/vm1" {
		t.Errorf("advisor_cost = %v %q", savings, rid)
	}

	var mg string
	if err := s.DB().QueryRowContext(ctx, "SELECT management_group FROM subscriptions").Scan(&mg); err != nil || mg != "Platform" {
		t.Errorf("management_group = %q, %v", mg, err)
	}

	targets, err := s.MetricTargets(ctx, []string{"Microsoft.Compute/virtualMachines"})
	if err != nil || len(targets) != 1 || targets[0].ID != "/subscriptions/AAAA-1111/resourceGroups/RG-ONE/providers/Microsoft.Compute/virtualMachines/vm1" {
		t.Errorf("targets = %+v, %v; want vm1 with its id as Azure spells it", targets, err)
	}
}

// Checks that loading the same days of metrics again replaces them.
func TestMetricsReplaceRange(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 2)
	// load stores two days of metrics with the given average.
	load := func(avg float64) {
		w := writeRows(t, s, "m.ndjson",
			`{"resourceId":"/subscriptions/A/x/VM1","namespace":"Microsoft.Compute/virtualMachines","metric":"Percentage CPU","unit":"Percent","ts":"2026-11-01T00:00:00Z","average":`+jsonNum(avg)+`,"maximum":90}`,
			`{"resourceId":"/subscriptions/A/x/VM1","namespace":"Microsoft.Compute/virtualMachines","metric":"Percentage CPU","unit":"Percent","ts":"2026-11-02T00:00:00Z","average":`+jsonNum(avg)+`,"maximum":null}`)
		if _, err := s.ReplaceMetrics(ctx, w, []string{"Microsoft.Compute/virtualMachines"}, start, end); err != nil {
			t.Fatal(err)
		}
	}
	load(10)
	load(20)
	var n int
	var avg, peak float64
	if err := s.DB().QueryRowContext(ctx, "SELECT count(*), avg(average), max(maximum) FROM metrics WHERE resource_id = '/subscriptions/a/x/vm1'").Scan(&n, &avg, &peak); err != nil {
		t.Fatal(err)
	}
	if n != 2 || avg != 20 || peak != 90 {
		t.Errorf("metrics = %d rows, avg %v, peak %v; want 2, 20, 90", n, avg, peak)
	}
}

// jsonNum writes a number as JSON text.
func jsonNum(f float64) string { b, _ := json.Marshal(f); return string(b) }

// Checks that resources take tags from their group and subscription, with their own tags
// winning.
func TestResourceTags(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Now()
	containers := writeRows(t, s, "c.ndjson",
		`{"id":"/subscriptions/S","name":"Prod","type":"microsoft.resources/subscriptions","subscriptionId":"S","tags":{"CostCenter":"cc-1","env":"prod"}}`,
		`{"id":"/subscriptions/S/resourceGroups/RG","name":"RG","type":"microsoft.resources/subscriptions/resourceGroups","subscriptionId":"S","resourceGroup":"RG","tags":{"team":"payments","Env":"staging"}}`,
		`{"id":"/subscriptions/S/resourceGroups/Other","name":"Other","type":"microsoft.resources/subscriptions/resourceGroups","subscriptionId":"S","resourceGroup":"Other"}`,
	)
	if _, err := s.ReplaceContainers(ctx, containers, now); err != nil {
		t.Fatal(err)
	}
	res := writeRows(t, s, "r.ndjson",
		// Its own env wins over the group's and the subscription's.
		`{"id":"/subscriptions/S/resourceGroups/RG/providers/Microsoft.Compute/disks/a","name":"a","type":"microsoft.compute/disks","subscriptionId":"S","resourceGroup":"RG","tags":{"ENV":"dev","note":""}}`,
		// No tags of its own: everything comes from its group and subscription.
		`{"id":"/subscriptions/S/resourceGroups/RG/providers/Microsoft.Compute/disks/b","name":"b","type":"microsoft.compute/disks","subscriptionId":"S","resourceGroup":"RG"}`,
		// Two spellings of team on one resource.
		`{"id":"/subscriptions/S/resourceGroups/Other/providers/Microsoft.Compute/disks/c","name":"c","type":"microsoft.compute/disks","subscriptionId":"S","resourceGroup":"Other","tags":{"Team":"x","team":"y"}}`,
	)
	if _, err := s.ReplaceResources(ctx, res, now); err != nil {
		t.Fatal(err)
	}
	// query runs q, which must return four text columns, and joins each row into one line.
	query := func(q string) []string {
		t.Helper()
		rows, err := s.DB().QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var a, b, c, d string
			if err := rows.Scan(&a, &b, &c, &d); err != nil {
				t.Fatal(err)
			}
			out = append(out, a+" "+b+" "+c+"="+d)
		}
		return out
	}
	// check compares the rows found with those expected.
	check := func(name string, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
			return
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s row %d = %q, want %q", name, i, got[i], want[i])
			}
		}
	}

	check("tags_by_scope", query(`SELECT scope, name, tag_key_as_set, tag_value FROM tags_by_scope ORDER BY scope, name, tag_key_as_set`), []string{
		"resource a ENV=dev", "resource a note=", "resource c Team=x", "resource c team=y",
		"resource_group RG Env=staging", "resource_group RG team=payments",
		"subscription Prod CostCenter=cc-1", "subscription Prod env=prod",
	})
	check("resource_tags for a", query(`SELECT source, tag_key, tag_key_as_set, tag_value FROM resource_tags WHERE name = 'a' ORDER BY tag_key, source`), []string{
		"subscription costcenter CostCenter=cc-1",
		"resource env ENV=dev", "resource_group env Env=staging", "subscription env env=prod",
		"resource note note=", "resource_group team team=payments",
	})
	check("effective_resource_tags", query(`SELECT name, source, tag_key, tag_value FROM effective_resource_tags ORDER BY name, tag_key`), []string{
		"a subscription costcenter=cc-1", "a resource env=dev", "a resource note=", "a resource_group team=payments",
		"b subscription costcenter=cc-1", "b resource_group env=staging", "b resource_group team=payments",
		"c subscription costcenter=cc-1", "c subscription env=prod", "c resource team=x",
	})
}

// The advisor report tells Advisor's alternatives apart, whichever way Azure spells the keys.
func TestAdvisorReportDetails(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	rec := func(name, ext string) string {
		return `{"id":"/subscriptions/s1/providers/Microsoft.Advisor/recommendations/` + name + `","name":"` + name +
			`","subscriptionId":"s1","properties":{"category":"Cost","impactedValue":"` + name + `","extendedProperties":` + ext + `}}`
	}
	adv := writeRows(t, s, "a.ndjson",
		rec("lower", `{"term":"P1Y","lookbackPeriod":"30","scope":"Single","displaySKU":"Standard_D8s_v5","region":"centralus"}`),
		rec("upper", `{"Term":"P3Y","LookbackPeriod":"Last60Days","Scope":"Shared","vmSize":"Standard_D2s_v5","location":"eastus"}`),
		rec("other", `{"term":"P5Y","lookbackPeriod":"unknown","targetSku":"Standard_B2s"}`),
		rec("resize", `{"annualSavingsAmount":"10"}`),
	)
	if _, err := s.ReplaceAdvisor(ctx, adv, time.Now()); err != nil {
		t.Fatal(err)
	}
	report, err := s.Report(ctx, "advisor", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range report["rows"].Rows {
		row := map[string]any{}
		for i, c := range report["rows"].Columns {
			row[c] = r[i]
		}
		got[fmt.Sprint(row["impacted_name"])] = fmt.Sprint(row["term"], "|", row["lookback_days"], "|", row["benefit_scope"], "|", row["sku"], "|", row["region"])
	}
	want := map[string]string{
		"lower":  "1 year|30|Single|Standard_D8s_v5|centralus",
		"upper":  "3 years|60|Shared|Standard_D2s_v5|eastus",
		"other":  "P5Y|<nil>|<nil>|Standard_B2s|<nil>",
		"resize": "<nil>|<nil>|<nil>|<nil>|<nil>",
	}
	if len(got) != len(want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %q, want %q", name, got[name], w)
		}
	}
}
