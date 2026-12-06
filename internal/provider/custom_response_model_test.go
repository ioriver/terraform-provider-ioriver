package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func customResponseRuleConfig(name, certID, id string, referenced bool) string {
	reference := ""
	if referenced {
		reference = fmt.Sprintf("custom_response_id = %q", id)
	}
	return fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name = "%s"
  description = "Custom response rule references test"
  certificates = [%q]
  config = {
    security = {
      enabled = true
      custom_responses = [{ uuid = %q, name = "blocked", status_code = 403, text = "blocked" }]
      custom_rules = [{
        name = "custom"
        action = "log"
        %s
        condition = { or = [{ and = [{ field = "http.request.path", operator = "begins_with", values = ["/admin"] }] }] }
      }]
      rate_limit = [{
        name = "rate"
        action = "log"
        %s
        num_of_requests = 10
        time_window_seconds = 60
        block_duration_seconds = 60
        condition = { or = [{ and = [{ field = "http.request.path", operator = "begins_with", values = ["/login"] }] }] }
      }]
    }
  }
}`, name, name, certID, id, reference, reference)
}

func TestAccIORiverService_CustomResponseRuleReferences(t *testing.T) {
	name := generateRandomResourceName()
	resourceName := serviceResourceType + "." + name
	certID := os.Getenv("IORIVER_TEST_CERT_ID")
	firstID := GenerateUUID()
	secondID := GenerateUUID()
	var testedObj TestedService
	config := func(id string, referenced bool) string {
		return customResponseRuleConfig(name, certID, id, referenced)
	}
	check := func(id string) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(resourceName, "config.security.custom_responses.0.uuid", id),
			resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.custom_response_id", id),
			resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.custom_response_id", id),
		)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{Config: config(firstID, true), Check: check(firstID)},
			{Config: config(firstID, true), PlanOnly: true},
			{Config: config(secondID, true), Check: check(secondID)},
			{Config: config(secondID, true), PlanOnly: true},
			{ResourceName: resourceName, ImportState: true, ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"config.behaviors"},
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 {
						return fmt.Errorf("got %d imported states", len(states))
					}
					for key, want := range map[string]string{
						"config.security.custom_responses.0.name":           "blocked",
						"config.security.custom_responses.0.uuid":           secondID,
						"config.security.custom_rules.0.custom_response_id": secondID,
						"config.security.rate_limit.0.custom_response_id":   secondID,
					} {
						if got := states[0].Attributes[key]; got != want {
							return fmt.Errorf("%s = %q, want %q", key, got, want)
						}
					}
					return nil
				}},
			{Config: config(secondID, false), Check: resource.ComposeTestCheckFunc(
				resource.TestCheckNoResourceAttr(resourceName, "config.security.custom_rules.0.custom_response_id"),
				resource.TestCheckNoResourceAttr(resourceName, "config.security.rate_limit.0.custom_response_id"),
			)},
			{Config: config(secondID, false), PlanOnly: true},
		},
	})
}

func TestCustomResponseRuleTerraformCreatePayload(t *testing.T) {
	t.Setenv("IORIVER_API_TOKEN", "test-token")
	const responseID = "697dd97d-437e-46f8-915f-1e28bab9df2c"
	captured := make(chan map[string]interface{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/services/create_from_service_config/" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var payload map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		captured <- payload
		http.Error(w, "payload capture complete", http.StatusBadRequest)
	}))
	defer server.Close()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf("provider \"ioriver\" { endpoint = %q }\n", server.URL+"/") +
				customResponseRuleConfig("response_test", "00000000-0000-4000-8000-000000000001", responseID, true),
			ExpectError: regexp.MustCompile("payload capture complete"),
		}},
	})
	select {
	case payload := <-captured:
		if got := payload["description"]; got != "Custom response rule references test" {
			t.Fatalf("service description = %v", got)
		}
		config := payload["service_config"].(map[string]interface{})
		response := config["custom_responses"].([]interface{})[0].(map[string]interface{})
		if response["uuid"] != responseID {
			t.Fatalf("response UUID = %v", response["uuid"])
		}
		waf := config["waf"].(map[string]interface{})
		for _, key := range []string{"custom", "rate_limit"} {
			rule := waf[key].([]interface{})[0].(map[string]interface{})
			if rule["block_custom_response_id"] != responseID {
				t.Fatalf("%s response UUID = %v", key, rule["block_custom_response_id"])
			}
		}
	default:
		t.Fatal("Terraform did not send the create request")
	}
}

func TestCustomResponseRuleReferencesRoundTrip(t *testing.T) {
	ctx := context.Background()
	const responseID = "697dd97d-437e-46f8-915f-1e28bab9df2c"
	responses, err := ListObjectValueFrom(ctx, CustomResponseAttrTypes(), []CustomResponseModel{{
		UUID: types.StringValue(responseID), Name: types.StringValue("blocked"),
		StatusCode: types.Int64Value(403), Headers: types.MapNull(types.StringType),
		Text: types.StringValue("blocked"), AttachedFileID: types.StringNull(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	sec := SecurityModel{
		Enabled: types.BoolValue(true), CustomResponses: responses,
		CustomRules: []WafCustomRuleModel{{
			Name: types.StringValue("custom"), Action: types.StringValue("log"),
			Enabled: types.BoolValue(true), BlockCustomResponseID: types.StringValue(responseID),
		}},
		RateLimit: []WafRateLimitRuleModel{{
			Name: types.StringValue("rate"), Action: types.StringValue("challenge"),
			Enabled: types.BoolValue(true), NumOfRequests: types.Int64Value(10),
			TimeWindowSeconds: types.Int64Value(60), BlockDurationSeconds: types.Int64Value(60),
			BlockCustomResponseID: types.StringValue(responseID),
		}},
	}
	security, diags := types.ObjectValueFrom(ctx, SecurityAttrTypes(), sec)
	if diags.HasError() {
		t.Fatal(diags)
	}
	config := &ServiceConfigModel{Security: security, Behaviors: defaultBehaviorsBlockObjectValue}
	transform := &ServiceTransformContext{SecurityConfigured: true}
	wire, err := config.ModelToMap(ctx, transform)
	if err != nil {
		t.Fatal(err)
	}
	if got := wire["custom_responses"].([]interface{})[0].(map[string]interface{})["uuid"]; got != responseID {
		t.Fatalf("response UUID = %v", got)
	}
	waf := wire["waf"].(map[string]interface{})
	for _, key := range []string{"custom", "rate_limit"} {
		if got := waf[key].([]interface{})[0].(map[string]interface{})["block_custom_response_id"]; got != responseID {
			t.Fatalf("%s response UUID = %v", key, got)
		}
	}
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	result, err := ServiceConfigMapToModel(ctx, decoded, transform, config)
	if err != nil {
		t.Fatal(err)
	}
	var actual SecurityModel
	if diags := result.Security.As(ctx, &actual, basetypes.ObjectAsOptions{}); diags.HasError() {
		t.Fatal(diags)
	}
	if !actual.CustomRules[0].BlockCustomResponseID.Equal(types.StringValue(responseID)) ||
		!actual.RateLimit[0].BlockCustomResponseID.Equal(types.StringValue(responseID)) {
		t.Fatalf("rule references not preserved: %+v", actual)
	}
}

func TestCustomResponseUUIDPlanModifier(t *testing.T) {
	ctx := context.Background()
	elemType := types.ObjectType{AttrTypes: CustomResponseAttrTypes()}
	entry := func(name string, id types.String) attr.Value {
		return types.ObjectValueMust(CustomResponseAttrTypes(), map[string]attr.Value{
			"uuid": id, "name": types.StringValue(name), "status_code": types.Int64Value(403),
			"headers": types.MapNull(types.StringType), "text": types.StringNull(),
			"attached_file_id": types.StringNull(),
		})
	}
	list := func(entries ...attr.Value) types.List { return types.ListValueMust(elemType, entries) }
	state := list(entry("existing", types.StringValue("old")))
	for _, tc := range []struct {
		name         string
		plan, config types.List
		want         types.String
	}{
		{"change configured UUID", list(entry("existing", types.StringValue("new"))), list(entry("existing", types.StringValue("new"))), types.StringValue("new")},
		{"new configured UUID", list(entry("new", types.StringValue("new"))), list(entry("new", types.StringValue("new"))), types.StringValue("new")},
		{"preserve generated UUID", list(entry("existing", types.StringUnknown())), list(entry("existing", types.StringNull())), types.StringValue("old")},
		{"unknown configured UUID", list(entry("existing", types.StringUnknown())), list(entry("existing", types.StringUnknown())), types.StringUnknown()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &planmodifier.ListResponse{PlanValue: tc.plan}
			CustomResponseListPlanModifier().PlanModifyList(ctx, planmodifier.ListRequest{
				ConfigValue: tc.config, PlanValue: tc.plan, StateValue: state,
			}, resp)
			got := resp.PlanValue.Elements()[0].(types.Object).Attributes()["uuid"].(types.String)
			if !got.Equal(tc.want) {
				t.Fatalf("UUID = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestCustomResponseUUIDsFollowNamesOnSwap(t *testing.T) {
	ctx := context.Background()
	elemType := types.ObjectType{AttrTypes: CustomResponseAttrTypes()}
	entry := func(name string, id types.String, status int64) attr.Value {
		return types.ObjectValueMust(CustomResponseAttrTypes(), map[string]attr.Value{
			"uuid": id, "name": types.StringValue(name), "status_code": types.Int64Value(status),
			"headers": types.MapNull(types.StringType), "text": types.StringNull(),
			"attached_file_id": types.StringNull(),
		})
	}
	list := func(entries ...attr.Value) types.List { return types.ListValueMust(elemType, entries) }
	state := list(entry("a", types.StringValue("id-a"), 403), entry("b", types.StringValue("id-b"), 403))
	for _, tc := range []struct {
		name         string
		config, plan types.List
	}{
		{
			name:   "pure swap with generated UUIDs",
			config: list(entry("b", types.StringNull(), 403), entry("a", types.StringNull(), 403)),
			plan:   list(entry("b", types.StringUnknown(), 403), entry("a", types.StringUnknown(), 403)),
		},
		{
			name:   "swap and edit with generated UUIDs",
			config: list(entry("b", types.StringNull(), 429), entry("a", types.StringNull(), 403)),
			plan:   list(entry("b", types.StringValue("id-a"), 429), entry("a", types.StringValue("id-b"), 403)),
		},
		{
			name:   "swap and edit with configured UUID",
			config: list(entry("b", types.StringValue("new-id-b"), 429), entry("a", types.StringNull(), 403)),
			plan:   list(entry("b", types.StringValue("new-id-b"), 429), entry("a", types.StringUnknown(), 403)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &planmodifier.ListResponse{PlanValue: tc.plan}
			CustomResponseListPlanModifier().PlanModifyList(ctx, planmodifier.ListRequest{
				ConfigValue: tc.config, PlanValue: tc.plan, StateValue: state,
			}, resp)
			want := map[string]string{"a": "id-a", "b": "id-b"}
			if tc.name == "swap and edit with configured UUID" {
				want["b"] = "new-id-b"
			}
			for _, elem := range resp.PlanValue.Elements() {
				attrs := elem.(types.Object).Attributes()
				name := attrs["name"].(types.String).ValueString()
				id := attrs["uuid"].(types.String)
				if id.IsNull() || id.IsUnknown() || id.ValueString() != want[name] {
					t.Fatalf("response %q has UUID %s, want %q", name, id, want[name])
				}
			}
		})
	}
}

func TestCustomResponseModelRoundTrip(t *testing.T) {
	ctx := context.Background()
	headers, diags := types.MapValueFrom(ctx, types.StringType, map[string]string{"content-type": "text/html"})
	if diags.HasError() {
		t.Fatal(diags)
	}
	for _, body := range []string{"text", "attachment", "empty"} {
		t.Run(body, func(t *testing.T) {
			model := CustomResponseModel{
				UUID: types.StringValue("697dd97d-437e-46f8-915f-1e28bab9df2c"),
				Name: types.StringValue("blocked"), StatusCode: types.Int64Value(403),
				Headers: headers, Text: types.StringNull(), AttachedFileID: types.StringNull(),
			}
			if body == "text" {
				model.Text = types.StringValue("blocked")
			}
			if body == "attachment" {
				model.AttachedFileID = types.StringValue("fde32731-b531-4489-b7e7-9e93732353eb")
			}
			list, err := ListObjectValueFrom(ctx, CustomResponseAttrTypes(), []CustomResponseModel{model})
			if err != nil {
				t.Fatal(err)
			}
			payload, err := customResponsesToMap(ctx, list)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := payload[0].(map[string]interface{})["attached_file"]; ok {
				t.Fatal("service config must not contain upload contents")
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			var decoded interface{}
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			actual, err := customResponsesFromMap(ctx, decoded, list)
			if err != nil {
				t.Fatal(err)
			}
			if !actual.Equal(list) {
				t.Fatalf("roundtrip changed response: %s", actual)
			}
		})
	}
}

func TestCustomResponseModelRejectsConflictingBody(t *testing.T) {
	ctx := context.Background()
	list, err := ListObjectValueFrom(ctx, CustomResponseAttrTypes(), []CustomResponseModel{{
		Name: types.StringValue("blocked"), StatusCode: types.Int64Value(403),
		Headers: types.MapNull(types.StringType),
		Text:    types.StringValue("blocked"), AttachedFileID: types.StringValue("file-id"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := customResponsesToMap(ctx, list); err == nil {
		t.Fatal("expected text and attachment conflict")
	}
}

func TestCustomResponseModelEmptyList(t *testing.T) {
	ctx := context.Background()
	elemType := types.ObjectType{AttrTypes: CustomResponseAttrTypes()}
	for _, explicit := range []bool{false, true} {
		prior := types.ListNull(elemType)
		if explicit {
			prior = types.ListValueMust(elemType, []attr.Value{})
		}
		actual, err := customResponsesFromMap(ctx, []interface{}{}, prior)
		if err != nil {
			t.Fatal(err)
		}
		if !actual.Equal(prior) {
			t.Fatalf("explicit=%t: empty/null distinction lost", explicit)
		}
	}
}

func TestCustomResponsesNestedSecurityWireRoundTrip(t *testing.T) {
	ctx := context.Background()
	if _, ok := ConfigAttributes()["custom_responses"]; ok {
		t.Fatal("custom responses must not be a top-level Terraform attribute")
	}
	if _, ok := SecurityAttributes()["custom_responses"]; !ok {
		t.Fatal("security must expose custom responses")
	}
	responses, err := ListObjectValueFrom(ctx, CustomResponseAttrTypes(), []CustomResponseModel{{
		UUID: types.StringValue("response-id"), Name: types.StringValue("blocked"),
		StatusCode: types.Int64Value(403), Headers: types.MapNull(types.StringType),
		Text: types.StringValue("blocked"), AttachedFileID: types.StringNull(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	securityAttrs := defaultSecurityValue.Attributes()
	securityAttrs["custom_responses"] = responses
	security, diags := types.ObjectValue(SecurityAttrTypes(), securityAttrs)
	if diags.HasError() {
		t.Fatal(diags)
	}
	config := &ServiceConfigModel{Security: security, Behaviors: defaultBehaviorsBlockObjectValue}
	transform := &ServiceTransformContext{SecurityConfigured: true}
	wire, err := config.ModelToMap(ctx, transform)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["custom_responses"].([]interface{}); !ok {
		t.Fatalf("expected top-level API custom_responses, got %T", wire["custom_responses"])
	}
	if _, ok := wire["waf"].(map[string]interface{})["custom_responses"]; ok {
		t.Fatal("responses must not be nested in the API waf object")
	}
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	result, err := ServiceConfigMapToModel(ctx, decoded, transform, config)
	if err != nil {
		t.Fatal(err)
	}
	var decodedSecurity SecurityModel
	if diags := result.Security.As(ctx, &decodedSecurity, basetypes.ObjectAsOptions{}); diags.HasError() {
		t.Fatal(diags)
	}
	if !decodedSecurity.CustomResponses.Equal(responses) {
		t.Fatalf("response changed on read: %s", decodedSecurity.CustomResponses)
	}
}
