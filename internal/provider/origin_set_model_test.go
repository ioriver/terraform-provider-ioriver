package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// ---------------------------------------------------------------------------
// HCL fixtures
// ---------------------------------------------------------------------------

func testAccServiceConfigOriginSetsSteps(idx int, resourceName string, certId string, domainHost string) string {
	var steps = []string{
		// Step 0: one origin set with default failover codes, domain mapped to it.
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name = "my-failover-set"
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,

		// Step 1: update failover_response_codes.
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name                    = "my-failover-set"
				failover_response_codes = [503, 504]
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,

		// Step 2: swap primary host.
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary2.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name                    = "my-failover-set"
				failover_response_codes = [503, 504]
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,

		// Step 3: re-point domain to a standalone origin.
		`
locals {
	standalone_id = "standalone-origin"
}

resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{
				name = local.standalone_id
				custom_origin = {
					host     = "standalone.example.com"
					protocol = "https"
				}
			},
			{name = "primary", custom_origin = {host = "primary2.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name = "my-failover-set"
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_mapping = local.standalone_id
					}
				]
			}
		]
	}
}`,

		// Step 4: remove origin set entirely.
		`
locals {
	standalone_id = "standalone-origin"
}

resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{
				name = local.standalone_id
				custom_origin = {
					host     = "standalone.example.com"
					protocol = "https"
				}
			}
		]
		origin_sets = []
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_mapping = local.standalone_id
					}
				]
			}
		]
	}
}`,

		// Step 5: add a second origin set (set1 at [0], set2 at [1]).
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
			{name = "primary-b", custom_origin = {host = "primary-b.example.com", protocol = "https"}},
			{name = "backup-b", custom_origin = {host = "failover-b.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name = "my-failover-set"
				origins = ["primary", "backup"]
			},
			{
				name = "my-failover-set-2"
				origins = ["primary-b", "backup-b"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,

		// Step 6: swap origin set order in HCL — pure reorder, no value changes.
		// Used as a plan-only step to verify NamedListPlanModifier suppresses the diff.
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
			{name = "primary-b", custom_origin = {host = "primary-b.example.com", protocol = "https"}},
			{name = "backup-b", custom_origin = {host = "failover-b.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name = "my-failover-set-2"
				origins = ["primary-b", "backup-b"]
			},
			{
				name = "my-failover-set"
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,

		// Step 7: swap order AND add failover_response_codes to set 2 simultaneously.
		// set2 at [0] (with new failover codes), set1 at [1] — reorder+update in one step.
		`
resource "ioriver_service" "%s" {
	name        = "%s"
	certificates = ["%s"]
	description = "origin-set acceptance test"
	config = {
		origins = [
			{name = "primary", custom_origin = {host = "primary.example.com", protocol = "https"}},
			{name = "backup", custom_origin = {host = "failover.example.com", protocol = "https"}},
			{name = "primary-b", custom_origin = {host = "primary-b.example.com", protocol = "https"}},
			{name = "backup-b", custom_origin = {host = "failover-b.example.com", protocol = "https"}},
		]
		origin_sets = [
			{
				name                    = "my-failover-set-2"
				failover_response_codes = [503, 504]
				origins = ["primary-b", "backup-b"]
			},
			{
				name = "my-failover-set"
				origins = ["primary", "backup"]
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_type    = "origin_set"
						target_mapping = "my-failover-set"
					}
				]
			}
		]
	}
}`,
	}

	return fmt.Sprintf(steps[idx], resourceName, resourceName, certId, domainHost)
}

func TestOriginSetCreateRequestIncludesOriginIDs(t *testing.T) {
	captured := make(chan map[string]interface{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/services/create_from_service_config/" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		captured <- payload
		http.Error(w, "payload captured", http.StatusBadRequest)
	}))
	defer server.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      fmt.Sprintf("provider \"ioriver\" { endpoint = %q }\n", server.URL+"/") + testAccServiceConfigOriginSetsSteps(0, "test", "00000000-0000-4000-8000-000000000001", "test.example.com"),
			ExpectError: regexp.MustCompile("payload captured"),
		}},
	})
	select {
	case payload := <-captured:
		config, ok := payload["service_config"].(map[string]interface{})
		if !ok {
			t.Fatalf("missing service_config in request: %#v", payload)
		}
		origins, ok := config["origins"].([]interface{})
		if !ok || len(origins) != 2 {
			t.Fatalf("expected two origins, got %#v", config["origins"])
		}
		sets, ok := config["origin_sets"].([]interface{})
		if !ok || len(sets) != 1 {
			t.Fatalf("expected one origin set, got %#v", config["origin_sets"])
		}
		set, ok := sets[0].(map[string]interface{})
		if !ok {
			t.Fatalf("invalid origin set: %#v", sets[0])
		}
		ids, ok := set["origin_ids"].([]interface{})
		if !ok || len(ids) != 2 {
			t.Fatalf("expected two origin IDs, got %#v", set["origin_ids"])
		}
		for i, raw := range origins {
			origin, ok := raw.(map[string]interface{})
			if !ok {
				t.Fatalf("invalid origin %d: %#v", i, raw)
			}
			uuid, ok := origin["uuid"].(string)
			if !ok || uuid == "" || uuid != ids[i] {
				t.Fatalf("origin %d does not match origin set ID: %#v, %#v", i, raw, ids[i])
			}
		}
	default:
		t.Fatal("create request was not captured")
	}
}

func TestOriginSetsToMapNewShapeAndSharedOrigin(t *testing.T) {
	ctx := context.Background()
	transform := &ServiceTransformContext{
		OriginNamesToUUIDs: map[string]string{
			"shared": "shared-uuid",
			"backup": "backup-uuid",
		},
		OriginProbeNamesToUUIDs: map[string]string{},
	}
	set := OriginSetModel{
		Uuid:                    types.StringValue("set-uuid"),
		Name:                    types.StringValue("set"),
		FailoverResponseCodes:   types.ListValueMust(types.Int64Type, []attr.Value{types.Int64Value(503)}),
		FailoverOnTrafficErrors: types.BoolValue(true),
		FailoverOnProbeError:    types.BoolValue(false),
		Probe:                   types.StringNull(),
		Origins: types.ListValueMust(types.StringType, []attr.Value{
			types.StringValue("shared"),
			types.StringValue("backup"),
		}),
	}

	rawSets, _, err := OriginSetsToMap(ctx, []OriginSetModel{set}, transform)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawSets) != 1 {
		t.Fatalf("expected one origin set, got %d", len(rawSets))
	}
	setMap := rawSets[0].(map[string]interface{})
	ids, ok := setMap["origin_ids"].([]interface{})
	if !ok || len(ids) != 2 {
		t.Fatalf("expected two origin_ids, got %#v", setMap["origin_ids"])
	}
	if ids[0] != "shared-uuid" || ids[1] != "backup-uuid" {
		t.Fatalf("expected origin name to UUID mapping, got %#v", ids)
	}
}

func TestOriginSetsFromMapResolvesOriginIDs(t *testing.T) {
	ctx := context.Background()
	transform := &ServiceTransformContext{
		DesiredOriginSetOrder:   []string{},
		OriginProbeNamesToUUIDs: map[string]string{},
		OriginNamesToUUIDs:      map[string]string{"origin-a": "origin-a"},
	}
	raw := []interface{}{map[string]interface{}{
		"uuid":                       "set-a",
		"name":                       "set",
		"origin_ids":                 []interface{}{"origin-a"},
		"failover_on_traffic_errors": true,
		"failover_on_probe_error":    false,
	}}
	sets, _, err := OriginSetsFromMap(ctx, raw, transform)
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) != 1 || sets[0].Origins.IsNull() || sets[0].Origins.IsUnknown() {
		t.Fatalf("unexpected origin set read result: %#v", sets)
	}
	names := []string{}
	if diags := sets[0].Origins.ElementsAs(ctx, &names, false); diags.HasError() {
		t.Fatal("failed to read origin names")
	}
	if len(names) != 1 || names[0] != "origin-a" {
		t.Fatalf("expected resolved origin name, got %#v", names)
	}
}

func TestValidateOriginProbeModel(t *testing.T) {
	probe := OriginProbeModel{
		Name:            types.StringValue("fast"),
		IntervalSeconds: types.Int64Value(1),
		TimeoutMs:       types.Int64Value(1500),
	}
	errs := ValidateOriginProbeModel(probe, 0)
	if len(errs) != 1 {
		t.Fatalf("expected probe timing validation error, got %#v", errs)
	}
}

func TestValidateOriginSetModelRequiresProbeAndEnabledOrigin(t *testing.T) {
	set := OriginSetModel{
		Name:                 types.StringValue("set"),
		FailoverOnProbeError: types.BoolValue(true),
		Probe:                types.StringNull(),
		Origins: types.ListValueMust(types.StringType, []attr.Value{
			types.StringValue("primary"),
			types.StringValue("backup"),
		}),
	}
	topOrigins := []OriginModel{
		{Name: types.StringValue("primary"), Disabled: types.BoolValue(true)},
		{Name: types.StringValue("backup"), Disabled: types.BoolValue(true)},
	}
	errs := ValidateOriginSetModel(context.Background(), set, 0, topOrigins, map[string]struct{}{})

	joined := fmt.Sprint(errs)
	if !strings.Contains(joined, "at least one enabled origin") {
		t.Fatalf("expected enabled-origin validation, got %#v", errs)
	}
	if !strings.Contains(joined, "no probe is configured") {
		t.Fatalf("expected probe validation, got %#v", errs)
	}
}
