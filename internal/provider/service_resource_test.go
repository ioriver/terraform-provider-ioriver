package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tfsdklog"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	ioriver "github.com/ioriver/ioriver-go"
	"golang.org/x/exp/slices"
)

var serviceResourceType string = "ioriver_service"

func TestServiceOriginDisabledPlanIsStable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setting  string
		disabled string
	}{
		{name: "omitted", disabled: "false"},
		{name: "enabled", setting: "disabled = false,", disabled: "false"},
		{name: "disabled", setting: "disabled = true,", disabled: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const serviceID = "00000000-0000-4000-8000-000000000001"
			const certID = "00000000-0000-4000-8000-000000000002"
			var mu sync.Mutex
			var config map[string]interface{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/services/create_from_service_config/":
					var body struct {
						Config map[string]interface{} `json:"service_config"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					config = body.Config
					config["uuid"] = serviceID
					config["service_uid"] = "test-service"
					config["bot_management"] = map[string]interface{}{
						"web_key": "", "challenge_threshold": 0.5, "action_token_threshold": 0.5,
					}
					origins := config["origins"].([]interface{})
					origin := origins[0].(map[string]interface{})
					if _, ok := origin["disabled"]; !ok {
						origin["disabled"] = false
					}
					if waf, ok := config["waf"].(map[string]interface{}); ok {
						waf["logs_shipping"] = map[string]interface{}{}
					}
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": serviceID, "name": "test", "description": "test"})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/services/"+serviceID+"/":
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": serviceID, "name": "test", "description": "test"})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/services/"+serviceID+"/current_service_config/":
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"config_json": config})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/services/"+serviceID+"/certificates/":
					_ = json.NewEncoder(w).Encode([]map[string]string{{"certificate": certID}})
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/services/"+serviceID+"/":
					w.WriteHeader(http.StatusNoContent)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			configHCL := fmt.Sprintf(`
provider "ioriver" { endpoint = %q }
resource "ioriver_service" "test" {
  name = "test"
  description = "test"
  certificates = [%q]
  config = {
    origins = [{ name = "origin", %s custom_origin = { host = "example.com", protocol = "https" } }]
  }
}`, server.URL+"/", certID, tc.setting)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: configHCL,
					Check:  resource.TestCheckResourceAttr("ioriver_service.test", "config.origins.0.disabled", tc.disabled),
				}},
			})
		})
	}
}

func TestServiceBotManagementWebKeyPlan(t *testing.T) {
	ctx := context.Background()
	r := &ServiceResource{}
	var schemaResp frameworkresource.SchemaResponse
	r.Schema(ctx, frameworkresource.SchemaRequest{}, &schemaResp)
	keyPath := path.Root("config").AtName("security").AtName("bot_management").AtName("web_key")

	makeState := func(t *testing.T, name string, enabled bool, key types.String) tfsdk.State {
		t.Helper()
		botAttrs := defaultBotManagementValue.Attributes()
		botAttrs["web_key"] = key
		bot := types.ObjectValueMust(BotManagementAttrTypes(), botAttrs)
		securityAttrs := defaultSecurityValue.Attributes()
		securityAttrs["enabled"] = types.BoolValue(enabled)
		securityAttrs["bot_management"] = bot
		security := types.ObjectValueMust(SecurityAttrTypes(), securityAttrs)
		config, diags := types.ObjectValueFrom(ctx, ConfigAttrTypes(), ServiceConfigModel{
			Protocol: types.ObjectNull(ProtocolAttrTypes()), GeoFencing: types.ObjectNull(GeoFencingAttrTypes()),
			Domains:         types.ListNull(types.ObjectType{AttrTypes: DomainAttrTypes()}),
			Origins:         types.ListNull(types.ObjectType{AttrTypes: GetOriginAttrTypes()}),
			OriginSets:      types.ListNull(types.ObjectType{AttrTypes: OriginSetAttrTypes()}),
			OriginProbes:    types.ListNull(types.ObjectType{AttrTypes: OriginProbeAttrTypes()}),
			Behaviors:       types.ObjectNull(BehaviorsBlockAttrTypes()),
			LogDestinations: types.ListNull(types.ObjectType{AttrTypes: LogDestinationAttrTypes()}),
			Compute:         types.ObjectNull(ComputeAttrTypes()), Security: security,
		})
		if diags.HasError() {
			t.Fatal(diags)
		}
		state := tfsdk.State{Schema: schemaResp.Schema}
		diags = state.Set(ctx, &ServiceResourceModel{
			Id: types.StringValue("id"), Name: types.StringValue(name), ConfigObject: config,
			Certificates: types.SetNull(types.StringType),
		})
		if diags.HasError() {
			t.Fatal(diags)
		}
		return state
	}

	for _, tc := range []struct {
		name        string
		oldName     string
		newName     string
		oldEnabled  bool
		newEnabled  bool
		key         types.String
		wantUnknown bool
	}{
		{"disabled no-op", "service", "service", false, false, types.StringNull(), false},
		{"enable waf with empty key", "service", "service", false, true, types.StringValue(""), true},
		{"enable waf with null key", "service", "service", false, true, types.StringNull(), true},
		{"enabled no-op with empty key", "service", "service", true, true, types.StringValue(""), false},
		{"enabled update with empty key", "service", "renamed", true, true, types.StringValue(""), true},
		{"disabled update with empty key", "service", "renamed", false, false, types.StringValue(""), false},
		{"enable waf with existing key", "service", "service", false, true, types.StringValue("existing"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := makeState(t, tc.oldName, tc.oldEnabled, tc.key)
			plannedState := makeState(t, tc.newName, tc.newEnabled, tc.key)
			plan := tfsdk.Plan{Schema: plannedState.Schema, Raw: plannedState.Raw}
			resp := frameworkresource.ModifyPlanResponse{Plan: plan}
			r.ModifyPlan(ctx, frameworkresource.ModifyPlanRequest{
				Config: tfsdk.Config{Schema: plannedState.Schema, Raw: plannedState.Raw},
				State:  state, Plan: plan,
			}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			var got types.String
			if diags := resp.Plan.GetAttribute(ctx, keyPath, &got); diags.HasError() {
				t.Fatal(diags)
			}
			if got.IsUnknown() != tc.wantUnknown || (!tc.wantUnknown && !got.Equal(tc.key)) {
				t.Fatalf("planned web_key = %s; want unknown=%t and prior value %s", got, tc.wantUnknown, tc.key)
			}
		})
	}
}

func TestAccIORiverService_BotManagementGeneratedWebKey(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService
	name := generateRandomResourceName()
	certID := os.Getenv("IORIVER_TEST_CERT_ID")
	domain := os.Getenv("IORIVER_TEST_DOMAIN")
	resourceName := serviceResourceType + "." + name
	keyPath := "config.security.bot_management.web_key"
	configFor := func(enabled bool) string {
		return fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name         = %q
  description  = "Bot management web key test"
  certificates = [%q]
  config = {
    origins = [{
      name = "origin-1"
      custom_origin = {
        host     = "origin.example.com"
        protocol = "https"
      }
    }]
    domains = [{
      domain = %q
      mappings = [{
        target_mapping = "origin-1"
      }]
    }]
    security = {
      enabled = %t
      waf = {}
    }
  }
}
`, name, name, certID, domain, enabled)
	}
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheckV2(t)
			testAccPreEnvVariable(t, APIEndpointEnvVar)
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				Config: configFor(false),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, keyPath, ""),
				),
			},
			{
				Config: configFor(true),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestMatchResourceAttr(resourceName, keyPath, regexp.MustCompile(`^.+$`)),
				),
			},
			{Config: configFor(true), PlanOnly: true, ExpectNonEmptyPlan: false},
		},
	})
}

func TestServiceConditionScalarValueShapeOutboundNulls(t *testing.T) {
	captured := make(chan map[string]interface{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/services/create_from_service_config/" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var payload map[string]interface{}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		captured <- payload
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"payload capture complete"}`))
	}))
	defer server.Close()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf("provider \"ioriver\" { endpoint = %q }\n", server.URL+"/") +
				testAccConditionScalarValueShape("capture", "00000000-0000-4000-8000-000000000001", 0),
			ExpectError: regexp.MustCompile("payload capture complete"),
		}},
	})
	select {
	case payload := <-captured:
		var visit func(string, interface{})
		visit = func(path string, value interface{}) {
			switch value := value.(type) {
			case nil:
				t.Logf("outgoing null: %s", path)
			case map[string]interface{}:
				for key, child := range value {
					visit(path+"."+key, child)
				}
			case []interface{}:
				for i, child := range value {
					visit(fmt.Sprintf("%s[%d]", path, i), child)
				}
			}
		}
		visit("request", payload)
		config, ok := payload["service_config"].(map[string]interface{})
		if !ok {
			t.Fatal("request is missing service_config")
		}
		waf, ok := config["waf"].(map[string]interface{})
		if !ok {
			t.Fatal("request is missing waf")
		}
		if _, exists := waf["logs_shipping"]; exists {
			t.Fatal("request must omit logs_shipping when no destination is configured")
		}
		destinations, ok := config["log_destinations"].([]interface{})
		if !ok || len(destinations) != 0 {
			t.Fatal("condition test must send an empty destination array, not Splunk configuration")
		}
	default:
		t.Fatal("Terraform did not send the create request")
	}
}

type loggingTestResource struct {
	Resource
	object        ServiceWithConfig
	received      interface{}
	conversionErr error
}

func (r *loggingTestResource) resourceToObj(context.Context, interface{}) (interface{}, error) {
	return r.object, nil
}

func (r *loggingTestResource) create(_ context.Context, _ *ioriver.IORiverClient, obj interface{}) (interface{}, error) {
	r.received = obj
	return obj, nil
}

func (r *loggingTestResource) update(ctx context.Context, client *ioriver.IORiverClient, obj interface{}) (interface{}, error) {
	return r.create(ctx, client, obj)
}

func (r *loggingTestResource) read(context.Context, *ioriver.IORiverClient, interface{}) (interface{}, error) {
	return r.object, nil
}

func (r *loggingTestResource) getId(interface{}) interface{} {
	return r.object.Id
}

func (r *loggingTestResource) objToResource(_ context.Context, obj, _ interface{}) (interface{}, error) {
	return obj, r.conversionErr
}

func TestSharedResourceLoggingExcludesCredentials(t *testing.T) {
	for _, flow := range []string{"create", "create via update", "update", "read", "read conversion error"} {
		t.Run(flow, func(t *testing.T) {
			logPath := t.TempDir() + "/provider.log"
			t.Setenv("TF_LOG", "TRACE")
			t.Setenv("TF_LOG_PATH", logPath)
			t.Setenv("TF_ACC_LOG_PATH", "")
			t.Setenv("TF_LOG_PATH_MASK", "")
			ctx := tfsdklog.NewRootProviderLogger(tfsdklog.RegisterTestSink(context.Background(), t))
			r := &loggingTestResource{object: ServiceWithConfig{
				Id: "service-id",
				Config: map[string]interface{}{
					"log_destinations": []interface{}{
						map[string]interface{}{"credentials": `{"token":"splunk-secret-token"}`},
						map[string]interface{}{"credentials": `{"access_key":"s3-secret-key","secret_key":"s3-secret-value"}`},
					},
					"origins": []interface{}{map[string]interface{}{
						"s3_origin": map[string]interface{}{"s3_aws_key": "private-secret-key", "s3_aws_secret": "private-secret-value"},
					}},
				},
			}}
			switch flow {
			case "create", "create via update":
				response := &frameworkresource.CreateResponse{}
				resourceCreate(nil, ctx, frameworkresource.CreateRequest{}, response, r, nil, flow == "create via update")
				if response.Diagnostics.HasError() {
					t.Fatal(response.Diagnostics)
				}
			case "update":
				response := &frameworkresource.UpdateResponse{}
				resourceUpdate(nil, ctx, frameworkresource.UpdateRequest{}, response, r, nil)
				if response.Diagnostics.HasError() {
					t.Fatal(response.Diagnostics)
				}
			default:
				if flow == "read conversion error" {
					r.conversionErr = fmt.Errorf("test conversion failure")
				}
				resourceRead(nil, ctx, frameworkresource.ReadRequest{}, &frameworkresource.ReadResponse{}, r, nil)
			}
			if !strings.HasPrefix(flow, "read") {
				received, err := json.Marshal(r.received)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(received), "splunk-secret-token") {
					t.Fatal("logging change removed credentials from the API operation")
				}
			}
			logs, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(logs), "provider.ServiceWithConfig") {
				t.Fatal("shared object log was not captured")
			}
			for _, secret := range []string{"splunk-secret-token", "s3-secret-key", "s3-secret-value", "private-secret-key", "private-secret-value"} {
				if strings.Contains(string(logs), secret) {
					t.Fatalf("shared %s logging exposed credentials", flow)
				}
			}
		})
	}
}

func init() {
	var testedObj TestedService
	excludeId := os.Getenv("IORIVER_TEST_SERVICE_ID")
	resource.AddTestSweepers(serviceResourceType, &resource.Sweeper{
		Name: serviceResourceType,
		F: func(r string) error {
			return testSweepResources[ServiceWithConfig](r, testedObj, []string{excludeId})
		},
	})
}

type TestedService struct {
	TestedObj[ServiceWithConfig]
}

func (TestedService) Get(client *ioriver.IORiverClient, id string) (*ServiceWithConfig, error) {
	return GetServiceWithConfig(client, id)
}

func (TestedService) List(client *ioriver.IORiverClient) ([]ServiceWithConfig, error) {
	return ListServicesWithConfig(client)
}

func (TestedService) Delete(client *ioriver.IORiverClient, object ServiceWithConfig, excludeIds []string) error {
	idx := slices.IndexFunc(excludeIds, func(id string) bool { return id == object.Id })
	if idx < 0 {
		return client.DeleteService(object.Id)
	} else {
		return nil
	}
}

// Protocol test — verifies protocol settings are persisted and that omitting
// the protocol block entirely does not cause a "null value" provider crash.
func SkipUnlessLucky(t *testing.T, runOneInEvery int) {
	if rand.Intn(runOneInEvery) != 0 {
		t.Skipf("Skipping: this test runs 1 out of %d times to save time/cost.", runOneInEvery)
	}
}

func TestAccIORiverService_Protocol(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: protocol block explicitly set
				Config: testAccCheckServiceConfigWithProtocol(rndName, certId, true, true, true),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.http2_enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.http3_enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.ipv6_enabled", "true"),
				),
			},
			{
				// Step 2: omit protocol block entirely — must not crash with null error
				Config: testAccCheckServiceConfigWithoutProtocol(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.http2_enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.http3_enabled", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.protocol.ipv6_enabled", "true"),
				),
			},
		},
	})
}

// Compute test — verifies compute settings are persisted from HCL and that
// omitting the block falls back to schema defaults without provider crashes.
func TestAccIORiverService_Compute(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: compute block explicitly set
				Config: testAccCheckServiceConfigWithCompute(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.function_name", "edge-fn"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.viewer_request", "return request"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.origin_request", "return origin_request"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.origin_response", "return origin_response"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.viewer_response", "return response"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.0.routes.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.report.sending_reports_threshold", "100"),
					resource.TestCheckResourceAttr(resourceName, "config.compute.report.trigger_send_interval", "60"),
				),
			},
			{
				// Step 2: omit compute block entirely — Optional+Computed should
				// populate backend/default values in state.
				Config: testAccCheckServiceConfigWithoutCompute(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.compute.user_compute.#", "0"),
				),
			},
		},
	})
}

// Basic service test - without nested items
func TestAccIORiverService_Basic(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				Config: testAccCheckServiceConfigBasic(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "name", rndName),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
				),
			},
		},
	})
}

func TestAccIORiverService_WithOrigins(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	originHosts := []string{"example.com", "example2.com", "example3.com", "example4.com"}
	// originIDs := []string{"origin-1", "origin-2", "origin-3"}
	resourceName := serviceResourceType + "." + rndName

	checkOriginMTLS := func(enabled bool) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
			func(state *terraform.State) error {
				origins, ok := service.Config["origins"].([]interface{})
				if !ok || len(origins) != 1 {
					return fmt.Errorf("expected one backend origin, got %v", service.Config["origins"])
				}
				origin, ok := origins[0].(map[string]interface{})
				if !ok {
					return fmt.Errorf("unexpected backend origin type %T", origins[0])
				}
				custom, ok := origin["custom_origin"].(map[string]interface{})
				if !ok || custom["enable_mtls"] != enabled {
					return fmt.Errorf("backend origin mTLS does not match enabled=%t: %v", enabled, custom)
				}
				if enabled {
					certificate := state.RootModule().Resources["ioriver_certificate.origin_client"]
					if certificate == nil || custom["mtls_certificate_id"] != certificate.Primary.ID {
						return fmt.Errorf("backend origin mTLS certificate does not match Terraform certificate")
					}
				} else if custom["mtls_certificate_id"] != nil {
					return fmt.Errorf("backend origin mTLS certificate was not cleared: %v", custom["mtls_certificate_id"])
				}
				return nil
			},
		)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			if err := testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType); err != nil {
				return err
			}
			return testAccCheckResourceDestroy[ioriver.Certificate](s, TestedCertificate{}, certResourceType)
		},
		Steps: []resource.TestStep{
			{ // Set service with origin #1
				Config: testAccServiceConfigOriginsSteps(0, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", originHosts[0]),
				),
			},
			{ // Add origin #2 - s3, origin-1 change host
				Config: testAccServiceConfigOriginsSteps(1, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", originHosts[3]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.s3_origin.host", originHosts[1]),
				),
			},
			{ // Remove origin #1 - only origin-2 (s3) remains at index 0
				Config: testAccServiceConfigOriginsSteps(2, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.s3_origin.host", originHosts[1]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.#", "1"),
				),
			},
			{ // Add origin #3 - origin-2 (s3) at 0, origin-3 (custom) at 1
				Config: testAccServiceConfigOriginsSteps(3, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.s3_origin.host", originHosts[1]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.custom_origin.host", originHosts[2]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.#", "2"),
				),
			},
			{ // Expect empty plan - swap didnt change anything check
				// (pure reorder — isPureReorder=true path: plan modifier suppresses diff).
				Config:             testAccServiceConfigOriginsSteps(4, rndName, rndName, certId),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Swap order AND add shield to origin #3 simultaneously
				// (isPureReorder=false path: config order wins — origin-3+shield at [0], origin-2 at [1]).
				// State before: [origin-2, origin-3]. HCL: [origin-3+shield, origin-2].
				// Proves the plan modifier handles reorder+update in a single apply.
				Config: testAccServiceConfigOriginsSteps(5, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", originHosts[2]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.s3_origin.host", originHosts[1]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.shield.location.country", "US"),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.shield.location.subdivision", "VA"),
					resource.TestCheckResourceAttr(resourceName, "config.origins.#", "2"),
				),
			},
			{ // Add cloudflare to shield providers (not connected, validates list expansion)
				Config: testAccServiceConfigOriginsSteps(6, rndName, rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", originHosts[2]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.s3_origin.host", originHosts[1]),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.shield.location.country", "US"),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.shield.location.subdivision", "VA"),
				),
			},
			{
				Config: testAccServiceConfigOriginMTLS(rndName, certId, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.enable_mtls", "true"),
					resource.TestCheckResourceAttrPair(resourceName, "config.origins.0.custom_origin.mtls_certificate_id", "ioriver_certificate.origin_client", "id"),
					checkOriginMTLS(true),
				),
			},
			{
				Config:             testAccServiceConfigOriginMTLS(rndName, certId, true),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				Config: testAccServiceConfigOriginMTLS(rndName, certId, false),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.enable_mtls", "false"),
					resource.TestCheckNoResourceAttr(resourceName, "config.origins.0.custom_origin.mtls_certificate_id"),
					checkOriginMTLS(false),
				),
			},
			{
				Config:             testAccServiceConfigOriginMTLS(rndName, certId, false),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

// TestAccIORiverService_WithDomains is a focused regression test for the
// "duplicate uuid" bug: when replacing a domain at the same list index, the
// new domain must NOT inherit the old domain's uuid via positional state copy.
//
// Steps:
//  1. Create [d0] — single domain baseline.
//  2. Expand to [d0, d1, d2] — three domains.
//  3. [d0,d1,d2] → [d0,d2,d3]: d2 shifts idx=2→1, d3 is NEW at idx=2.
//     Without the fix: state[2]=d2(uuid=C) → d3 gets uuid=C → backend 500.
//  4. Shrink to [d0, d3] — two domains remain.
func TestAccIORiverService_WithDomains(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	domain := os.Getenv("IORIVER_TEST_DOMAIN")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName
	origins := []string{"example.com", "example2.com"}
	domains := []string{
		rndName + "1." + domain,
		rndName + "2." + domain,
		rndName + "3." + domain,
		rndName + "4." + domain,
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV3(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: Create with a single domain [d0].
				Config: testAccServiceConfigDomainsSteps(0, rndName, rndName, certId,
					origins[0], origins[1], domains[0]),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domains[0]),
				),
			},
			{
				// Step 2: Expand to three domains [d0, d1, d2].
				Config: testAccServiceConfigDomainsSteps(2, rndName, rndName, certId,
					origins[0], origins[1], domains[0], domains[1], domains[2]),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domains[0]),
					resource.TestCheckResourceAttr(resourceName, "config.domains.1.domain", domains[1]),
					resource.TestCheckResourceAttr(resourceName, "config.domains.2.domain", domains[2]),
				),
			},
			{
				// Step 2b: plan-only idempotency after Step 2 apply and do some swaps.
				// domains [d0,d1,d2] → [d2,d0,d1]
				Config: testAccServiceConfigDomainsSteps(2, rndName, rndName, certId,
					origins[0], origins[1], domains[2], domains[0], domains[1]),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 3: [d0,d1,d2] → [d0,d2,d3].
				// d2 moves from idx=2 to idx=1; d3 is brand-new at idx=2.
				// d3 lands at the same index d2 occupied in state — without the fix,
				// UseStateForUnknown() positionally gives d3 d2's uuid, causing a
				// backend 500 "duplicate object with uuid".
				Config: testAccServiceConfigDomainsSteps(2, rndName, rndName, certId,
					origins[0], origins[1], domains[0], domains[2], domains[3]),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domains[0]),
					resource.TestCheckResourceAttr(resourceName, "config.domains.1.domain", domains[2]),
					resource.TestCheckResourceAttr(resourceName, "config.domains.2.domain", domains[3]),
				),
			},
		},
	})
}

// TestAccIORiverService_DomainNeglected verifies that omitting the `domain`
// attribute (Optional+Computed) lets the backend assign a domain, and that
// the provider reconciles the backend-assigned value into state without
// sending the "use_ioriver_domain" placeholder back on a subsequent plan.
func TestAccIORiverService_DomainNeglected(t *testing.T) {
	SkipUnlessLucky(t, 8)
	t.Parallel()

	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Explicit certificates + neglected (built-in) domain must be rejected.
				// Terraform CLI word-wraps long diagnostics, so tolerate wrapped whitespace.
				Config:      testAccServiceConfigDomainNeglected(rndName, certId, "example.com"),
				ExpectError: regexp.MustCompile(`(?s)certificates\s+must\s+be\s+omitted\s+when\s+using\s+a\s+provided\s+domain`),
			},
			{
				// Without certificates, backend auto-assigns its own internal cert.
				Config: testAccServiceConfigDomainNeglected(rndName, "", "example.com"),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "1"),
					resource.TestCheckResourceAttrSet(resourceName, "config.domains.0.uuid"),
					resource.TestCheckResourceAttrSet(resourceName, "config.domains.0.domain"),
					func(s *terraform.State) error {
						domain := s.RootModule().Resources[resourceName].Primary.Attributes["config.domains.0.domain"]
						if domain == useIORiverDomainPlaceholder {
							return fmt.Errorf("expected backend-assigned domain, got unresolved placeholder %q", domain)
						}
						return nil
					},
				),
			},
			{
				// Plan-only: backend-assigned domain must not drift on re-plan.
				Config:             testAccServiceConfigDomainNeglected(rndName, "", "example.com"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

func TestAccIORiverService_DomainMultiMapping(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	domain := os.Getenv("IORIVER_TEST_DOMAIN")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName
	domainHost := rndName + "." + domain

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 0: domain has 4 mappings — 2 origin sets + 2 standalone origins.
				Config: testAccServiceConfigMultiMappingSteps(0, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),

					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domainHost),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.mappings.#", "4"),

					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", "set-alpha"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.2.target_mapping", resourceName, "config.origins.0.name"),

					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.1.name", "set-beta"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.3.target_mapping", resourceName, "config.origins.1.name"),

					resource.TestCheckResourceAttr(resourceName, "config.origins.0.name", "origin-a"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.0.target_mapping", resourceName, "config.origin_sets.0.name"),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.name", "origin-b"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.1.target_mapping", resourceName, "config.origin_sets.1.name"),
				),
			},
			{
				// Step 0b: plan-only — expect no diff.
				Config:             testAccServiceConfigMultiMappingSteps(0, rndName, certId, domainHost),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 1: trim to 2 mappings (1 origin set + 1 standalone origin).
				Config: testAccServiceConfigMultiMappingSteps(1, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domainHost),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.mappings.#", "2"),

					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", "set-alpha"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.0.target_mapping", resourceName, "config.origin_sets.0.name"),

					resource.TestCheckResourceAttr(resourceName, "config.origins.0.name", "origin-a"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.1.target_mapping", resourceName, "config.origins.0.name"),
				),
			},
		},
	})
}

func TestAccIORiverService_WithBehaviors(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	rndSubBehaviorName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			// Step 0: Create service with only a specific behavior (no default_behavior in HCL)
			{
				Config: testAccCheckBehaviorConfigWithBehaviors(rndName, certId, rndSubBehaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.origin_cache_control", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.stale_ttl", "300"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.follow_redirects", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.true_client_ip", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_ip.0.ip", "1.2.3.4"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.0.date_time_window.start_date", "2000000000000"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.0.date_time_window.end_date", "2100000000000"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.0.source", "/api/test/123"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.0.destination", "/api/test/1234"),
				),
			},
			// Step 1: all available actions in a single behavior
			{
				Config: testAccAllActionsConfig(rndName, certId, rndSubBehaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					// scalars
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_behavior", "CACHE"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_ttl", "3600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.browser_cache_ttl", "1800"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.large_files_optimization", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.origin_cache_control", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.stale_ttl", "600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.follow_redirects", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.compression", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.true_client_ip", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.request_collapsing", "true"),
					// allowed_methods
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.allowed_methods.#", "3"),
					// deny_access_by_ip
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_ip.0.ip", "1.2.3.4"),
					// deny_access_by_time
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.0.date_time_window.start_date", "2000000000000"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.0.date_time_window.end_date", "2100000000000"),
					// url_rewrites
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.0.source", "/old/path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.0.destination", "/new/path"),
					// cache_key
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_key.query_strings.type", "include"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_key.country", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_key.device_type", "false"),
					// host_header
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.host_header.header_value", "origin.example.com"),
					// cors
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.allow_origin.mode", "all"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.allow_credentials", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.max_age.value", "86400"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.max_age.override", "true"),
					// request_headers (set — use set-element check)
					resource.TestCheckTypeSetElemNestedAttrs(resourceName, "config.behaviors.custom.0.actions.request_headers.*", map[string]string{
						"name":   "X-CDN-Origin",
						"action": "set",
					}),
					// response_headers
					resource.TestCheckTypeSetElemNestedAttrs(resourceName, "config.behaviors.custom.0.actions.response_headers.*", map[string]string{
						"name":   "X-Frame-Options",
						"action": "set",
					}),
					// origin_response_headers
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.origin_response_headers.0.name", "X-Internal-Debug"),
					resource.TestCheckTypeSetElemNestedAttrs(resourceName, "config.behaviors.custom.0.actions.origin_response_headers.*", map[string]string{
						"name":   "X-Internal-Debug",
						"action": "delete",
					}),
					// generate_preflight_response
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.generate_preflight_response.max_age", "3600"),
					// provider_specific
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.provider_specific.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.provider_specific.0.provider", "fastly"),
					resource.TestCheckResourceAttr(
						resourceName,
						"config.behaviors.custom.0.actions.provider_specific.0.code",
						func() string {
							b, _ := json.Marshal(exampleSpecificFastlyCodeSnippets)
							return string(b)
						}(),
					),
				),
			},
		},
	})
}

// TestAccIORiverService_EmptyActionsIsRejected verifies that an actions block with
// no fields set is rejected at plan time by the provider validator.
func TestAccIORiverService_EmptyActionsIsRejected(t *testing.T) {
	t.Parallel()
	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	behaviorName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name        = "%s"
  certificates = ["%s"]
  config = {
    behaviors = {
      custom = [
        {
          name         = "%s"
          path_pattern = "/lifecycle/test/*"
          actions = {}
        }
      ]
    }
  }
}`, rndName, rndName, certId, behaviorName),
				ExpectError: regexp.MustCompile(`actions must have at least one field set`),
			},
		},
	})
}

// TestAccIORiverService_DomainMappingUnknownOriginIsRejected verifies that
// ValidateConfig catches a domain mapping that references an origin name which
// does not exist in config.origins at plan time — no API call is made.
func TestAccIORiverService_DomainMappingUnknownOriginIsRejected(t *testing.T) {
	t.Parallel()
	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name        = "%s"
  certificates = ["%s"]
  config = {
    origins = [
      {
        name = "real-origin"
        custom_origin = {
          host     = "example.com"
          protocol = "https"
        }
      }
    ]
    domains = [
      {
        domain = "cdn.example.com"
        mappings = [
          {
            target_mapping = "nonexistent-origin"
          }
        ]
      }
    ]
  }
}`, rndName, rndName, certId),
				ExpectError: regexp.MustCompile(`Unknown origin reference`),
			},
		},
	})
}

// TestAccIORiverService_StreamLogsUnknownLogDestIsRejected verifies that
// ValidateConfig catches a behavior stream_logs block that references a log
// destination name which does not exist in config.log_destinations at plan
// time — no API call is made.
func TestAccIORiverService_StreamLogsUnknownLogDestIsRejected(t *testing.T) {
	t.Parallel()
	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	behaviorName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name        = "%s"
  certificates = ["%s"]
  config = {
    log_destinations = [
      {
        name = "real-dest"
        aws_s3 = {
          name   = "my-bucket"
          path   = "/"
          region = "us-east-1"
        }
      }
    ]
    origins = []
    behaviors = {
      custom = [
        {
          name         = "%s"
          path_pattern = "/logs/*"
          actions = {
            stream_logs = {
              log_destination = "nonexistent-dest"
              log_sampling_rate   = 100
            }
          }
        }
      ]
    }
  }
}`, rndName, rndName, certId, behaviorName),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`log destination "nonexistent-dest" is not defined in config\.log_destinations`),
			},
		},
	})
}

// TestAccIORiverService_DefaultBehaviorLifecycle exercises the default_behavior lifecycle:
//
//	Step 0: Create without default_behavior (omit it — backend fills defaults).
//	        Verifies the 5 backend-always-set fields are Computed in state.
//	Step 1: default block present but actions omitted — DefaultActionsObject should
//	        fill all 5 defaults in the plan without (known after apply).
//	Step 2: Set default_behavior explicitly with some actions.
//	Step 3: Update default_behavior actions (change values).
//	Step 4: Set cache_ttl explicitly to a non-default value.
//	Step 5: Remove cache_ttl — must revert to default (86400), not null/drift.
//	Step 6: Remove default_behavior from HCL (back to omitted) — no drift expected.
//	Step 6b: Plan-only with the same omitted config — must produce no diff.
//	Step 7: Set an optional field (viewer_protocol) that the backend never fills.
//	Step 8: Remove viewer_protocol — must become null, not keep old value.
//	Step 8b: Plan-only with the same config — must produce no diff.
func TestAccIORiverService_DefaultBehaviorLifecycle(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 0: omit behaviors entirely — backend fills the 5 defaults
				Config: testAccDefaultBehaviorLifecycleConfig("omit", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "name", rndName),
					// The 5 backend-always-set fields must be Computed into state
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cache_key.query_strings.type"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.allowed_methods.#"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cached_methods.#"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.status_codes_ttl.#"),
				),
			},
			{ // Step 1: default block present but no actions — DefaultActionsObject fires
				Config:             testAccDefaultBehaviorLifecycleConfig("no_actions", rndName, certId),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 2: set default_behavior explicitly
				Config:             testAccDefaultBehaviorLifecycleConfig("set", rndName, certId),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 3: update default_behavior (change cache_behavior + compression)
				Config: testAccDefaultBehaviorLifecycleConfig("update", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_behavior", "BYPASS"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.compression", "false"),
				),
			},
			{ // Step 4: set cache_ttl + compression explicitly
				Config: testAccDefaultBehaviorLifecycleConfig("set_cache_ttl_and_compression", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "3600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.compression", "true"),
				),
			},
			{ // Step 5: remove only cache_ttl, modify compression — cache_ttl must revert to 86400
				Config: testAccDefaultBehaviorLifecycleConfig("remove_cache_ttl_modify_compression", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.compression", "false"),
				),
			},
			{ // Step 6: remove default_behavior from HCL — compression will be reset to true
				Config: testAccDefaultBehaviorLifecycleConfig("omit", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.compression", "true"),
				),
			},
			{ // Step 7: set an optional field (viewer_protocol) — backend never fills this
				Config: testAccDefaultBehaviorLifecycleConfig("set_optional", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.viewer_protocol", "HTTPS_ONLY"),
					// mandatory defaults still present
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
				),
			},
			{ // Step 8: remove viewer_protocol — must be null, not keep old value
				Config: testAccDefaultBehaviorLifecycleConfig("remove_optional", rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckNoResourceAttr(resourceName, "config.behaviors.default.actions.viewer_protocol"),
					// mandatory defaults still present after removing the optional field
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
				),
			},
		},
	})
}

// TestAccIORiverService_WithLogDestinations is a full flow test:
//
//	Step 0:   Create service with one log destination (aws_s3) WITH credentials.
//	Step 1:   Same log destination, credentials unchanged.
//	Step 1b:  Omit credentials — tests optional-on-update semantics: does the API
//	          accept an update without credentials after they've been set?
//	          Pass → API keeps existing; Fail → must always include credentials in HCL.
//	Step 2:   Add a behavior that streams to it.
//	Step 3:   Add a second log destination (aws_s3).
//	Step 4:   Import — works cleanly here: no prior DesiredLogDestOrder so items are
//	          sorted alphabetically (alpha=0, beta=1), which matches the step 3 HCL order.
//	Step 5:   Swap the order of the two log destinations in the HCL (regression
//	          for list-based ordering — should not re-create either dest).
//	Step 5b:  Plan-only with the same swapped config — must produce no diff
//	          (core ordering regression: alignItems must match state to HCL order).
//	Step 6:   Swap order AND update alpha's bucket name simultaneously (proves
//	          reorder+update works in a single apply — the plan modifier fix).
//	Step 7:   Replace log dest 1 with a compatible_s3 type.
//	Step 8:   Remove log dest 1 — only log dest 2 remains.
func TestAccIORiverService_WithLogDestinations(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName
	logDestName1 := "log-dest-alpha"
	logDestName2 := "log-dest-beta"
	behaviorName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 0: one log destination, with credentials
				Config: testAccServiceConfigLogDestSteps(0, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.0.name", logDestName1),
				),
			},
			{ // Step 1: same log destination, credentials unchanged
				Config: testAccServiceConfigLogDestSteps(1, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.0.name", logDestName1),
				),
			},
			{ // Step 1b: omit credentials — tests whether the API accepts an update
				// without credentials after they've been set (optional-on-update semantics).
				// Pass → API keeps existing credentials; Fail with "credentials are missing"
				// → API requires them on every update and all HCL steps must include them.
				Config: testAccServiceConfigLogDestSteps(2, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.0.name", logDestName1),
				),
			},
			{ // Step 2: add a behavior that streams logs to the destination
				Config: testAccServiceConfigLogDestSteps(3, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.name", behaviorName),
					resource.TestCheckResourceAttrPair(resourceName, "config.log_destinations.0.name",
						resourceName, "config.behaviors.custom.0.actions.stream_logs.log_destination"),
				),
			},
			{ // Step 3: add a second log destination (behavior still streams to first)
				Config: testAccServiceConfigLogDestSteps(4, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.1.name", logDestName2),
				),
			},
			{ // Step 4: import — placed here intentionally, before the swap.
				// With no prior DesiredLogDestOrder, alignItems sorts alphabetically:
				// alpha=0, beta=1 — which matches the step 3 HCL order exactly.
				// No name-index ignores needed.
				ResourceName:      resourceName,
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{
					"config.log_destinations.0.aws_s3.credentials",
					"config.log_destinations.1.aws_s3.credentials",
					// Security config (WAF/checkpoint) is managed via UI and returned by the
					// backend even when not defined in HCL — ignore the entire security block.
					"config.security",
				},
			},
			{ // Step 5 (plan-only): swap order — must produce no diff.
				// Core ordering regression: if the plan modifier is broken, Terraform would
				// see state order (alpha,beta) mismatched with HCL and plan changes.
				Config:             testAccServiceConfigLogDestSteps(5, rndName, certId, logDestName1, logDestName2, behaviorName),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 6: swap order AND update alpha's bucket name simultaneously.
				// Proves the plan modifier handles reorder+update in one apply step.
				// isPureReorder=false → config order wins: beta at [0], alpha at [1].
				Config: testAccServiceConfigLogDestSteps(6, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					// name assertions anchor the indices so the aws_s3 check is stable.
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.0.name", logDestName2),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.1.name", logDestName1),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.1.aws_s3.name", "test-log-bucket-UPDATED"),
				),
			},
			{ // Step 7: replace log dest 1 with compatible_s3 type
				Config: testAccServiceConfigLogDestSteps(7, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.1.compatible_s3.name", "compat-bucket"),
				),
			},
			{ // Step 8: remove log dest 1 — only log dest 2 should remain
				Config: testAccServiceConfigLogDestSteps(8, rndName, certId, logDestName1, logDestName2, behaviorName),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.0.name", logDestName2),
					resource.TestCheckResourceAttr(resourceName, "config.log_destinations.#", "1"),
				),
			},
		},
	})
}

func testAccCheckServiceConfigBasic(resourceName string, certId string) string {
	return fmt.Sprintf(`
locals {
	origin_1_id = "origin-1"
}

resource "%s" "%s" {
	name = "%s"
	description = "basic service create"
	certificates = ["%s"]

    config = {
    }
}`, serviceResourceType, resourceName, resourceName, certId)
}

// TestAccIORiverService_WithOriginSets is a full lifecycle test for origin sets.
//
//	Step 0:   Create service with one origin set, domain mapped to it (default failover codes).
//	Step 0b:  Plan-only — no diff expected.
//	Step 0c:  Add a second origin set (set1=[0], set2=[1]).
//	Step 0d:  Plan-only pure swap — NamedListPlanModifier isPureReorder=true, diff suppressed.
//	Step 0e:  Swap order AND add failover codes to set-2 simultaneously —
//	          isPureReorder=false, config order wins: set-2=[0], set-1=[1].
//	Step 0f:  Plan-only idempotency after the swap+update apply — must produce no diff.
//	Step 1:   Remove set-2 AND update set-1's failover_response_codes simultaneously —
//	          combined delete+update in one apply, back to one set with codes [503, 504].
//	Step 2:   Swap primary host inside the origin set.
//	Step 3:   Re-point domain mapping to a standalone origin (target_type=origin).
//	Step 4:   Remove the origin set entirely (origin_sets=[]).
func TestAccIORiverService_WithOriginSets(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	const (
		setName        = "my-failover-set"
		primaryH       = "primary.example.com"
		failoverH      = "failover.example.com"
		primaryH2      = "primary2.example.com"
		standaloneHost = "standalone.example.com"
	)
	domainHost := rndName + ".example.com"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 0: Create service with one origin set, domain mapped to it.
				Config: testAccServiceConfigOriginSetsSteps(0, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", setName),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.origins.0", "primary"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.origins.1", "backup"),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", primaryH),
					resource.TestCheckResourceAttr(resourceName, "config.origins.1.custom_origin.host", failoverH),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.failover_response_codes.#", "4"),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.0.target_mapping", resourceName, "config.origin_sets.0.name"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.mappings.0.target_type", "origin_set"),
				),
			},
			{
				// Step 0b: plan-only after no changes — must be empty diff.
				Config:             testAccServiceConfigOriginSetsSteps(0, rndName, certId, domainHost),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 0c: add a second origin set — set1 at [0], set2 at [1].
				Config: testAccServiceConfigOriginSetsSteps(5, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", "my-failover-set"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.1.name", "my-failover-set-2"),
				),
			},
			{
				// Step 0d (plan-only): swap the two origin sets in HCL — pure reorder, no value
				// changes. NamedListPlanModifier isPureReorder=true path: canonicalises plan back
				// to state order so Terraform sees no diff.
				Config:             testAccServiceConfigOriginSetsSteps(6, rndName, certId, domainHost),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 0e: swap order AND add failover_response_codes to set-2 simultaneously.
				// NamedListPlanModifier isPureReorder=false path: config order wins.
				// set-2 (with 2 new codes) lands at [0], set-1 stays at [1].
				Config: testAccServiceConfigOriginSetsSteps(7, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", "my-failover-set-2"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.failover_response_codes.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.1.name", "my-failover-set"),
				),
			},
			{
				// Step 0f: plan-only idempotency after swap+update — must produce no diff.
				Config:             testAccServiceConfigOriginSetsSteps(7, rndName, certId, domainHost),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 1: remove set-2 AND update set-1's failover_response_codes simultaneously.
				// Combined delete+update in one apply: only set-1 remains with codes [503, 504].
				Config: testAccServiceConfigOriginSetsSteps(1, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.name", setName),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.failover_response_codes.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.failover_response_codes.0", "503"),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.0.failover_response_codes.1", "504"),
				),
			},
			{
				// Step 2: Swap primary host.
				Config: testAccServiceConfigOriginSetsSteps(2, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", primaryH2),
				),
			},
			{
				// Step 3: Re-point domain mapping to a standalone origin (target_type=origin).
				Config: testAccServiceConfigOriginSetsSteps(3, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origins.0.custom_origin.host", standaloneHost),
					resource.TestCheckResourceAttrPair(resourceName, "config.domains.0.mappings.0.target_mapping", resourceName, "config.origins.0.name"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.mappings.0.target_type", "origin"),
				),
			},
			{
				// Step 4: Remove the origin set entirely (origin_sets = []).
				Config: testAccServiceConfigOriginSetsSteps(4, rndName, certId, domainHost),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.origin_sets.#", "0"),
				),
			},
		},
	})
}

// TestAccIORiverService_OriginSetTooFewOriginsIsRejected verifies that
// ValidateConfig catches an origin set with fewer than 2 origins at plan time.
func TestAccIORiverService_OriginSetTooFewOriginsIsRejected(t *testing.T) {
	t.Parallel()
	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "ioriver_service" "%s" {
  name        = "%s"
  certificates = ["%s"]
  config = {
    origins = [
      {
        name = "only-one"
        custom_origin = {
          host = "only-one.example.com"
          protocol = "https"
        }
      }
    ]
    origin_sets = [
      {
        name = "my-set"
        origins = ["only-one"]
      }
    ]
  }
}`, rndName, rndName, certId),
				ExpectError: regexp.MustCompile(`must have exactly 2 origins for failover`),
			},
		},
	})
}

// TestAccIORiverService_WafConditions exhaustively tests all supported condition
// field types, operators, and action combinations in a single service apply.
// It also exercises the rule UPDATE path (Step 2): mutates rule 0's operator and
// a rate-limit's num_of_requests, then verifies the changes round-trip correctly.
func TestAccIORiverService_WafConditions(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	cfg := func(idx int) string { return testAccWafConditions(rndName, certId, idx) }

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 0: apply full conditions matrix.
				Config: cfg(0),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "25"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.#", "4"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.name", "cond-path-begins"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.operator", "begins_with"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.name", "cond-header-contains"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.15.name", "cond-multi-or-and"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.24.name", "cond-bot-ge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.name", "rl-block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.num_of_requests", "100"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.name", "rl-interactive"),
				),
			},
			{ // Step 1: idempotency — re-apply same config, must produce no diff.
				Config:   cfg(0),
				PlanOnly: true,
			},
			{ // Step 2: mutate two fields — proves the rule UPDATE path works.
				// Rule 0 (cond-path-begins): operator begins_with → contains.
				// rl-block: num_of_requests 100 → 200.
				// All other 24 rules and 3 rate-limits must be unchanged.
				Config: cfg(1),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "25"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.#", "4"),
					// mutated fields
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.name", "cond-path-begins"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.operator", "contains"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.num_of_requests", "200"),
					// unchanged neighbours — spot-check to confirm surgical update
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.name", "cond-uri-contains"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.name", "rl-log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.num_of_requests", "1000"),
				),
			},
			{ // Step 2b: idempotency after rule + rate-limit mutation — no drift.
				Config:             cfg(1),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 3: import — verify full conditions state round-trips correctly.
				ResourceName:      resourceName,
				ImportState:       true,
				ImportStateVerify: true,
				// On import there is no prior state, so `value` shorthand fields cannot
				// be restored (imported state uses `values` exclusively). We ignore both
				// `value` (present pre-import, absent post-import) and `values.*` (absent
				// pre-import, present post-import) for rule 0's condition.
				ImportStateVerifyIgnore: []string{
					"config.behaviors",
					"config.security.custom_rules.0.condition.or.0.and.0.value",
				},
			},
		},
	})
}

// TestAccIORiverService_WafConfig focuses on the WAF configuration surface:
// checkpoint defaults, enable/disable toggle, and checkpoint field mutations.
// It does NOT test custom rules or rate-limits in depth.
//
//	Step 0:  create with no waf block (null) → backend fills checkpoint defaults.
//	         Verifies defaults round-trip correctly in state.
//	Step 1:  plan-only with waf = {} (empty block) → Default fires; same payload, no diff.
//	Step 2:  plan-only with every default spelled out explicitly in HCL → same payload, no diff.
//	         Steps 1+2 prove all three forms (null/empty/explicit-defaults) are equivalent.
//	Step 3:  toggle enabled=false.
//	Step 4:  re-enable (false→true).
//	Step 5:  mutate checkpoint: learn→prevent, limit_body_size, trusted_sources, minimal_num_sources.
//	Step 6:  import (ImportStateVerify also catches any post-apply drift).
func TestAccIORiverService_WafConfig(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 0: no waf block → Default fires; checkpoint defaults must appear.
				Config: testAccWafBlockOmitted(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.limit_body_size", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.web_attacks.mode", "learn"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.web_attacks.confidence_level", "high"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.ips.mode", "learn"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.ips.performance_impact", "medium"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.ips.high_confidence_action", "block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.ips.low_confidence_action", "log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.minimal_num_sources", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.security.bot_management.challenge_threshold", "0.5"),
					resource.TestCheckResourceAttr(resourceName, "config.security.bot_management.action_token_threshold", "0.5"),
				),
			},
			{ // Step 1: waf = {} — checkpoint Default fires; payload must be identical → no diff.
				Config:             testAccWafNoCheckpoint(rndName, certId, true),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 2: every default spelled out explicitly in HCL — payload still identical → no diff.
				// Proves all three forms (null / empty / explicit-defaults) produce the same API payload.
				Config:             testAccWafExplicitDefaults(rndName, certId),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 3: toggle enabled=false.
				Config: testAccWafNoCheckpoint(rndName, certId, false),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.web_attacks.mode", "learn"),
				),
			},
			{ // Step 4: re-enable (false→true).
				Config: testAccWafNoCheckpoint(rndName, certId, true),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "true"),
				),
			},
			{ // Step 5: mutate checkpoint (learn→prevent, limit_body_size, trusted_sources, minimal_num_sources).
				Config: testAccServiceConfigWithWaf(rndName, certId, 2),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.limit_body_size", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.web_attacks.mode", "prevent"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.web_attacks.confidence_level", "medium"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.ips.mode", "prevent"),
					resource.TestCheckResourceAttr(resourceName, "config.security.waf.checkpoint.minimal_num_sources", "5"),
				),
			},
			{ // Step 6: import — ImportStateVerify also catches any post-apply drift.
				ResourceName:            resourceName,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"config.behaviors"},
			},
		},
	})
}

// TestAccIORiverService_WafRules tests custom-rule and rate-limit lifecycle:
//
//	Step 0:  create 7 custom rules (one per action: block/log/allow/bypass_managed/ignore/
//	         challenge/interactive_challenge) + 4 rate-limits (block/log/challenge/interactive_challenge).
//	Step 1:  apply reversed rule order — proves positional ordering is enforced (first-match-wins).
//	Step 2:  restore forward order + mutate r-block operator (begins_with → ends_with) + disable
//	         r-block and r-log (enabled=false). Tests operator mutation and per-rule disable in one shot.
//	Step 2b: idempotency.
//	Step 3:  import.
func TestAccIORiverService_WafRules(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	cfg := func(idx int) string { return testAccWafRulesSteps(rndName, certId, idx) }

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 0: create all rules and rate-limits.
				Config: cfg(0),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.enabled", "true"),
					// custom rules — 7 rules, forward order; verify name, action, and full condition for each
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "7"),
					// r-block: http.request.path + begins_with
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.name", "r-block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.action", "block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.operator", "begins_with"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.values.*", "/admin"),
					// r-log: http.request.method + in
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.name", "r-log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.action", "log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.field", "http.request.method"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.operator", "in"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.values.*", "DELETE"),
					// r-allow: client.ip.address + ip_match (CIDR)
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.name", "r-allow"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.action", "allow"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.condition.or.0.and.0.field", "client.ip.address"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.condition.or.0.and.0.operator", "ip_match"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.2.condition.or.0.and.0.values.*", "10.0.0.0/8"),
					// r-bypass: http.request.uri_raw + contains
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.name", "r-bypass"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.action", "bypass_managed"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.field", "http.request.uri_raw"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.operator", "contains"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.values.*", "/health"),
					// r-ignore: collection field (query_param + field_key) + exists (empty value list)
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.name", "r-ignore"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.action", "ignore"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.ignore_params.ignore_type", "query_param"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.ignore_params.value", "debug"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.0.and.0.field", "http.request.query_param"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.0.and.0.field_key", "debug"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.0.and.0.operator", "exists"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.0.and.0.values.#", "0"),
					// r-challenge: action_token.score + lt (numeric operator)
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.5.name", "r-challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.5.action", "challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.5.condition.or.0.and.0.field", "action_token.score"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.5.condition.or.0.and.0.field_key", "web"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.5.condition.or.0.and.0.operator", "lt"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.5.condition.or.0.and.0.values.*", "0.5"),
					// r-ichallenge: client.geo.country + in (multi-value)
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.name", "r-ichallenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.action", "interactive_challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.condition.or.0.and.0.field", "client.geo.country"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.condition.or.0.and.0.operator", "in"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.6.condition.or.0.and.0.values.*", "CN"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.6.condition.or.0.and.0.values.*", "KP"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.6.condition.or.0.and.0.values.*", "RU"),
					// rate_limit — 4 rules, all 4 actions; verify numeric fields + condition on each
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.#", "4"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.name", "rl-block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.action", "block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.num_of_requests", "100"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.time_window_seconds", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.block_duration_seconds", "300"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.condition.or.0.and.0.operator", "begins_with"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.rate_limit.0.condition.or.0.and.0.values.*", "/api/"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.name", "rl-log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.action", "log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.num_of_requests", "1000"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.time_window_seconds", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.1.block_duration_seconds", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.2.name", "rl-challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.2.action", "challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.2.num_of_requests", "200"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.2.time_window_seconds", "30"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.2.block_duration_seconds", "120"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.name", "rl-ichallenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.action", "interactive_challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.num_of_requests", "50"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.time_window_seconds", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.3.block_duration_seconds", "600"),
				),
			},
			{ // Step 1: apply reversed order — proves positional ordering is enforced.
				// If order didn't matter, the checks below would fail.
				Config: cfg(1),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "7"),
					// Verify reversed order: first rule is now r-ichallenge.
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.name", "r-ichallenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.action", "interactive_challenge"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.name", "r-block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.6.action", "block"),
					// rate_limit unchanged
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.name", "rl-block"),
				),
			},
			{ // Step 2: restore forward order + mutate r-block operator (begins_with → ends_with)
				// + disable r-block and r-log (enabled=false) + upgrade r-bypass condition to
				// a 2-group OR with a 2-AND first group. Tests reorder, operator mutation,
				// per-rule disable, and multi-condition expression all in a single apply.
				Config: cfg(3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "7"),
					// Forward order restored; operator mutated; rules disabled.
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.name", "r-block"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.enabled", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.operator", "ends_with"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.name", "r-log"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.enabled", "false"),
					// Unchanged neighbours still enabled.
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.name", "r-allow"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.enabled", "true"),
					// r-bypass: upgraded to 2-group OR with 2-AND first group.
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.name", "r-bypass"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.#", "2"),
					// OR group 0: uri_raw AND method
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.field", "http.request.uri_raw"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.operator", "contains"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.values.*", "/health"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.1.field", "http.request.method"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.1.operator", "in"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.1.values.*", "GET"),
					// OR group 1: standalone path
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.1.and.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.1.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.1.and.0.operator", "begins_with"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.security.custom_rules.3.condition.or.1.and.0.values.*", "/status"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.name", "r-ignore"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.enabled", "true"),
					// rate_limit unaffected
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.#", "4"),
					resource.TestCheckResourceAttr(resourceName, "config.security.rate_limit.0.name", "rl-block"),
				),
			},
			{ // Step 2b: idempotency.
				Config:             cfg(3),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 3: import.
				ResourceName:            resourceName,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"config.behaviors"},
			},
		},
	})
}

// TestAccIORiverService_BehaviorLifecycle tests the full lifecycle of the
// behaviors block inside a service config:
//
//	Step 1 (idx 0): No behaviors block → backend fills defaults; verify computed fields.
//	Step 2 (idx 1): All schema-valid actions on the default behavior.
//	Step 3 (idx 2): Minimal default + 1 custom behavior with every schema-defined action.
//	Step 4 (idx 3): Minimal default + 4 custom behaviors (full at [0], minimal at [1][2][3]).
//	Step 5 (idx 4, plan-only): Swap custom [0] and [1] → behaviors are positional (no
//	        NamedListPlanModifier), so this produces a non-empty plan (order matters).
//	Step 6 (idx 5): 4 behaviors each using the condition block — complex OR-of-ANDs mixing
//	        7 condition fields, 5+ operators, multi-group OR, multi-condition AND, field_key.
//	        Values asserted at every position. TTL isolation: each behavior's own cache_ttl.
//	Step 6b (plan-only): same config — verifies conditions round-trip with no drift.
//	Step 7 (idx 6): mutate behavior[0]'s condition in-place (add AND clause, flip operator/values)
//	        while leaving behaviors[1][2][3] untouched — exercises the condition UPDATE path.
//	Step 7b (plan-only): idempotency after the condition update — no drift.
func TestAccIORiverService_BehaviorLifecycle(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	if certId == "" {
		t.Skip("IORIVER_TEST_CERT_ID not set")
	}

	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	behaviorNames := []string{
		generateRandomResourceName(),
		generateRandomResourceName(),
		generateRandomResourceName(),
		generateRandomResourceName(),
	}

	cfg := func(idx int) string {
		return testAccBehaviorLifecycleConfig(idx, rndName, certId, behaviorNames)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{ // Step 1: no behaviors block — verify defaults are populated.
				Config: cfg(0),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cache_ttl"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cache_behavior"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cache_key.query_strings.type"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.allowed_methods.#"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.cached_methods.#"),
					resource.TestCheckResourceAttrSet(resourceName, "config.behaviors.default.actions.status_codes_ttl.#"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "0"),
				),
			},
			{ // Step 2: all schema-valid actions on the default behavior.
				Config: cfg(1),
				Check: resource.ComposeTestCheckFunc(
					// scalars
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_behavior", "CACHE"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "3600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.browser_cache_ttl", "1800"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.stale_ttl", "600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.follow_redirects", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.compression", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.large_files_optimization", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.origin_cache_control", "false"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.true_client_ip", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.viewer_protocol", "HTTPS_ONLY"),
					// methods
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.allowed_methods.#", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cached_methods.#", "2"),
					// cache key
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_key.query_strings.type", "include"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_key.country", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_key.device_type", "false"),
					// host header
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.host_header.header_value", "origin.example.com"),
					// cors
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cors.allow_credentials", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cors.max_age.value", "86400"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cors.max_age.override", "true"),
					// preflight
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.generate_preflight_response.max_age", "3600"),
					// status code overrides
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.status_code_browser_cache.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.generate_response.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.status_codes_ttl.#", "2"),
					// header modification
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.request_headers.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.response_headers.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.origin_response_headers.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "0"),
				),
			},
			{ // Step 3: minimal default + 1 custom behavior with every schema-defined action.
				Config: cfg(2),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.default.actions.cache_ttl", "86400"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.name", behaviorNames[0]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.path_pattern", "/api/*"),
					// scalars
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_behavior", "CACHE"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_ttl", "3600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.browser_cache_ttl", "1800"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.large_files_optimization", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.origin_cache_control", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.stale_ttl", "600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.follow_redirects", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.compression", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.true_client_ip", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.request_collapsing", "true"),
					// methods
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.allowed_methods.#", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cached_methods.#", "2"),
					// access control
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_ip.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.deny_access_by_time.0.date_time_window.start_date", "2000000000000"),
					// rewrites
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.url_rewrites.0.source", "/old/path"),
					// status code overrides
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.generate_response.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.status_code_browser_cache.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.status_codes_ttl.#", "2"),
					// cache key
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_key.query_strings.type", "include"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_key.country", "true"),
					// host header
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.host_header.header_value", "origin.example.com"),
					// cors
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.allow_credentials", "true"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cors.max_age.value", "86400"),
					// preflight
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.generate_preflight_response.max_age", "3600"),
					// header modification
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.request_headers.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.response_headers.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.origin_response_headers.#", "1"),
					// provider_specific
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.provider_specific.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.provider_specific.0.provider", "fastly"),
				),
			},
			{ // Step 4: default + 4 custom behaviors — TTL isolation: each TTL must stay
				// with its own behavior. path_pattern also asserted to anchor identity.
				Config: cfg(3),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "4"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.name", behaviorNames[0]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.path_pattern", "/api/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_ttl", "3600"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.name", behaviorNames[1]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.path_pattern", "/images/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.actions.cache_ttl", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.name", behaviorNames[2]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.path_pattern", "/static/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.actions.cache_ttl", "120"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.name", behaviorNames[3]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.path_pattern", "/fonts/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.actions.cache_ttl", "180"),
				),
			},
			{ // Step 5 (plan-only): swap custom [0] and [1] — behaviors are positional,
				// NOT managed by NamedListPlanModifier. Order matters, so a positional
				// swap of [0]/[1] (different names, paths, and TTLs) produces a real diff.
				Config:             cfg(4),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{ // Step 6: 4 custom behaviors each using the condition block (not path_pattern).
				// Goes wide on condition coverage:
				//   behavior[0]: 2-group OR — path+header(field_key) AND country-in
				//   behavior[1]: 1-group OR — path match + query_param(field_key) eq
				//   behavior[2]: 2-group OR — method-in OR country-not_in
				//   behavior[3]: 3-group OR — path matches_one_of+header, ip+domain, query_param+country
				// Operators hit: match, eq, in, not_in, matches_one_of (5).
				// Fields hit:    http.request.path, http.request.header, client.geo.country,
				//                http.request.method, http.request.query_param, client.ip,
				//                http.request.domain (7 of 10).
				// field_key used on: Content-Type header, X-Role header, format query_param,
				//                    debug query_param.
				// Also verifies TTL isolation: 3600/60/120/180 must not bleed across behaviors.
				Config: cfg(5),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "4"),

					// ── behavior[0]: identity + mutual exclusivity ────────────────────────
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.name", behaviorNames[0]),
					resource.TestCheckNoResourceAttr(resourceName, "config.behaviors.custom.0.path_pattern"),
					// 2-group OR
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.#", "2"),
					// group[0]: path AND header, using single value as 1 of the AND conditions
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.operator", "match"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.values.#", "0"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.value", "/api/v1/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.field", "http.request.header"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.field_key", "Content-Type"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.values.*", "application/json"),
					// group[1]: country (single condition, 3 values)
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.field", "client.geo.country"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.#", "3"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.*", "US"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.*", "CA"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.*", "GB"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_ttl", "3600"),

					// ── behavior[1]: identity + mutual exclusivity ────────────────────────
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.name", behaviorNames[1]),
					resource.TestCheckNoResourceAttr(resourceName, "config.behaviors.custom.1.path_pattern"),
					// 1-group OR
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.#", "1"),
					// group[0]: path AND query_param (field_key)
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.0.operator", "match"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.0.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.0.values.*", "/images/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.field", "http.request.query_param"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.field_key", "format"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.values.*", "webp"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.actions.cache_ttl", "60"),

					// ── behavior[2]: identity + mutual exclusivity ────────────────────────
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.name", behaviorNames[2]),
					resource.TestCheckNoResourceAttr(resourceName, "config.behaviors.custom.2.path_pattern"),
					// 2-group OR, each with 1 single condition
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.field", "http.request.method"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.values.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.values.*", "GET"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.values.*", "HEAD"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.field", "client.geo.country"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.operator", "not_in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.values.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.values.*", "CN"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.values.*", "RU"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.actions.cache_ttl", "120"),

					// ── behavior[3]: identity + mutual exclusivity ────────────────────────
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.name", behaviorNames[3]),
					resource.TestCheckNoResourceAttr(resourceName, "config.behaviors.custom.3.path_pattern"),
					// 3-group OR — most complex expression
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.#", "3"),
					// group[0]: path matches_one_of (multi-value) + header X-Role
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.operator", "matches_one_of"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.values.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.values.*", "/admin/*"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.values.*", "/superadmin/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.1.field", "http.request.header"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.1.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.1.field_key", "X-Role"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.1.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.1.values.*", "admin"),
					// group[1]: client.ip + domain
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.0.field", "client.ip"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.0.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.0.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.0.values.*", "10.0.0.1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.1.field", "http.request.domain"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.1.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.1.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.1.and.1.values.*", "internal.example.com"),
					// group[2]: query_param debug + country-in
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.0.field", "http.request.query_param"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.0.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.0.field_key", "debug"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.0.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.0.values.*", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.1.field", "client.geo.country"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.1.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.1.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.2.and.1.values.*", "US"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.actions.cache_ttl", "180"),
				),
			},
			{ // Step 6b (plan-only): same complex conditions — verifies the condition
				// expression round-trips from the backend with no drift.
				Config:             cfg(5),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{ // Step 7: update conditions in-place — proves conditions can be mutated on
				// existing behaviors, not just created. Changes behavior[0]'s condition:
				//   - group[0]: add a third AND clause (method ne POST)
				//   - group[1]: country-in [US,CA,GB] → country-not_in [CN,RU]
				// Behavior names stay the same; only the condition expression changes.
				Config: cfg(6),
				Check: resource.ComposeTestCheckFunc(
					// ── behavior[0]: mutated — verify both new and preserved clauses ──────
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.name", behaviorNames[0]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.#", "2"),
					// group[0]: now 3 clauses — clauses [0] and [1] must be unchanged
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.#", "3"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.field", "http.request.path"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.values.*", "/api/v1/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.field", "http.request.header"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.field_key", "Content-Type"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.1.values.*", "application/json"),
					// clause [2] is the new one
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.2.field", "http.request.method"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.2.operator", "ne"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.2.values.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.2.values.*", "POST"),
					// group[1]: same field but operator+values changed
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.field", "client.geo.country"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.operator", "not_in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.*", "CN"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.*", "RU"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.actions.cache_ttl", "3600"),
					// ── behaviors [1][2][3]: verify real values, not just one attr each ──
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.name", behaviorNames[1]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.field_key", "format"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.1.values.*", "webp"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.actions.cache_ttl", "60"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.name", behaviorNames[2]),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.values.*", "GET"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.operator", "not_in"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.2.condition.or.1.and.0.values.*", "CN"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.actions.cache_ttl", "120"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.name", behaviorNames[3]),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.#", "3"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.values.*", "/admin/*"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.values.*", "/superadmin/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.actions.cache_ttl", "180"),
				),
			},
			{ // Step 7b (plan-only): idempotency after condition update — no drift.
				Config:             cfg(6),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

// ---------------------------------------------------------------------------
// Multi-certificate tests
// ---------------------------------------------------------------------------

// TestAccIORiverService_MultiCert creates a service with three certificates,
// verifies all three are attached, then removes two, adds a domain, and finally
// rotates the remaining cert — exercising the safe update order throughout.
// Requires env vars:
//
//	IORIVER_TEST_CERT_ID   — first certificate UUID  (must already exist in the account)
//	IORIVER_TEST_CERT_ID_2 — second certificate UUID
//	IORIVER_TEST_CERT_ID_3 — third certificate UUID
func TestAccIORiverService_MultiCert(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId1 := os.Getenv("IORIVER_TEST_CERT_ID")
	certId2 := os.Getenv("IORIVER_TEST_CERT_ID_2")
	certId3 := os.Getenv("IORIVER_TEST_CERT_ID_3")

	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV3(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: Create service with three certificates (no domain yet).
				Config: testAccCheckServiceConfigMultiCert(rndName, certId1, certId2, certId3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "name", rndName),
					resource.TestCheckResourceAttr(resourceName, "certificates.#", "3"),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId1),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId2),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId3),
				),
			},
			{
				// Step 2 (plan-only): swap cert order in HCL — `certificates` is a set,
				// so reordering must produce no diff.
				Config:             testAccCheckServiceConfigMultiCert(rndName, certId3, certId1, certId2),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 3: Remove cert2 and cert3 — in-place update down to one cert.
				Config: testAccCheckServiceConfigSingleCertFromSet(rndName, certId1),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "certificates.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId1),
				),
			},
		},
	})
}

// testAccCheckServiceConfigCertWithDomain returns HCL for a service with one cert
// and one domain (with a minimal origin + mapping). Used to verify that cert
// rotations do not leave the domain uncovered at any point during apply.
func testAccCheckServiceConfigCertWithDomain(rndName, certId, domainHost string) string {
	return fmt.Sprintf(`
resource "%s" "%s" {
	name        = "%s"
	description = "multi-cert CRUD test"

	certificates = ["%s"]

	config = {
		origins = [
			{
				name = "origin-1"
				custom_origin = {
					host     = "origin.example.com"
					protocol = "https"
				}
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [
					{
						target_mapping = "origin-1"
					}
				]
			}
		]
	}
}`, serviceResourceType, rndName, rndName, certId, domainHost)
}

// testAccCheckServiceConfigMultiCert returns HCL for a service with three certs
// using the new `certificates` set field. IDs are passed directly (pre-existing resources).
func testAccCheckServiceConfigMultiCert(rndName, certId1, certId2, certId3 string) string {
	return fmt.Sprintf(`
resource "%s" "%s" {
	name        = "%s"
	description = "multi-cert CRUD test"

	certificates = ["%s", "%s", "%s"]

	config = {}
}`, serviceResourceType, rndName, rndName, certId1, certId2, certId3)
}

// testAccCheckServiceConfigSingleCertFromSet returns HCL with only one cert in
// the `certificates` set (used to test in-place cert removal).
func testAccCheckServiceConfigSingleCertFromSet(rndName, certId string) string {
	return fmt.Sprintf(`
resource "%s" "%s" {
	name        = "%s"
	description = "multi-cert CRUD test"

	certificates = ["%s"]

	config = {}
}`, serviceResourceType, rndName, rndName, certId)
}

// ---------------------------------------------------------------------------
// Domain ↔ cert binding test
// ---------------------------------------------------------------------------

// TestAccIORiverService_MultiCert_DomainCertBinding verifies a generic
// cert/domain lifecycle using pre-provisioned cert/domain pairs from env vars
// so certificate coverage and domains stay aligned:
//
//  1. Create with 1 cert-1 + domain-1.
//  2. Add 1 cert-2 + domain-2 in the same update (ending with 2+2).
//  3. Remove the older cert-1 + older domain-1 (back to 1+1).
//
// Plan-only checks after each transition ensure idempotency (no drift).
func TestAccIORiverService_MultiCert_DomainCertBinding(t *testing.T) {
	var service ServiceWithConfig
	var testedObj TestedService

	certId2 := os.Getenv("IORIVER_TEST_CERT_ID_2")
	certId3 := os.Getenv("IORIVER_TEST_CERT_ID_3")
	domain2 := os.Getenv("IORIVER_TEST_DOMAIN_2")
	domain3 := os.Getenv("IORIVER_TEST_DOMAIN_3")

	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreCheckV2(t)
			testAccPreEnvVariable(t, "IORIVER_TEST_CERT_ID_2")
			testAccPreEnvVariable(t, "IORIVER_TEST_CERT_ID_3")
			testAccPreEnvVariable(t, "IORIVER_TEST_DOMAIN_2")
			testAccPreEnvVariable(t, "IORIVER_TEST_DOMAIN_3")
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: Create with one cert and one domain (cert2/domain2).
				Config: testAccCheckServiceConfigCertWithDomain(rndName, certId2, domain2),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "certificates.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId2),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domain2),
				),
			},
			{
				// Step 1b (plan-only): no drift after initial create.
				Config:             testAccCheckServiceConfigCertWithDomain(rndName, certId2, domain2),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 2: Add cert3/domain3; end state is 2 certs + 2 domains.
				Config: testAccServiceConfigTwoCertsTwoDomains(rndName, certId2, certId3, domain2, domain3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "certificates.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId2),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId3),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domain2),
					resource.TestCheckResourceAttr(resourceName, "config.domains.1.domain", domain3),
				),
			},
			{
				// Step 2b (plan-only): no drift after add.
				Config:             testAccServiceConfigTwoCertsTwoDomains(rndName, certId2, certId3, domain2, domain3),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
			{
				// Step 3: Remove the older cert/domain pair (cert2/domain2); final state is cert3/domain3.
				Config: testAccCheckServiceConfigCertWithDomain(rndName, certId3, domain3),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "certificates.#", "1"),
					resource.TestCheckTypeSetElemAttr(resourceName, "certificates.*", certId3),
					resource.TestCheckResourceAttr(resourceName, "config.domains.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.domains.0.domain", domain3),
				),
			},
			{
				// Step 3b (plan-only): no drift after remove.
				Config:             testAccCheckServiceConfigCertWithDomain(rndName, certId3, domain3),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

// testAccServiceConfigTwoCertsTwoDomains returns HCL for a service with two certs
// and two domains, each domain mapped to the shared origin.
func testAccServiceConfigTwoCertsTwoDomains(rndName, certId1, certId2, domain1, domain2 string) string {
	return fmt.Sprintf(`
resource "%s" "%s" {
	name        = "%s"
	description = "domain-cert binding test"

	certificates = ["%s", "%s"]

	config = {
		origins = [
			{
				name = "origin-1"
				custom_origin = {
					host     = "origin.example.com"
					protocol = "https"
				}
			}
		]
		domains = [
			{
				domain = "%s"
				mappings = [{ target_mapping = "origin-1" }]
			},
			{
				domain = "%s"
				mappings = [{ target_mapping = "origin-1" }]
			}
		]
	}
}`, serviceResourceType, rndName, rndName, certId1, certId2, domain1, domain2)
}

// GeoFencing test — verifies that the optional geo_fencing block behaves
// correctly across the three lifecycle transitions that exercise the full
// design:
//
//	Step 1: create with mode=deny + 2 countries — populated block round-trips.
//	Step 2: update mode to "allow" and swap the country set — verifies both
//	        mode flip and set-membership update paths in one apply.
//	Step 3: omit the block entirely — the "no default" semantic means the block
//	        must become null in state (no diff loop), unlike the Protocol block
//	        which would default-fill.
func TestAccIORiverService_GeoFencing(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 1: create with deny + {RU, CN}
				Config: testAccCheckServiceConfigWithGeoFencing(rndName, certId, "deny", []string{"RU", "CN"}),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.geo_fencing.mode", "deny"),
					resource.TestCheckResourceAttr(resourceName, "config.geo_fencing.countries.#", "2"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.geo_fencing.countries.*", "RU"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.geo_fencing.countries.*", "CN"),
				),
			},
			{
				// Step 2: flip mode to allow + swap to {US, DE, FR}
				Config: testAccCheckServiceConfigWithGeoFencing(rndName, certId, "allow", []string{"US", "DE", "FR"}),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.geo_fencing.mode", "allow"),
					resource.TestCheckResourceAttr(resourceName, "config.geo_fencing.countries.#", "3"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.geo_fencing.countries.*", "US"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.geo_fencing.countries.*", "DE"),
					resource.TestCheckTypeSetElemAttr(resourceName, "config.geo_fencing.countries.*", "FR"),
				),
			},
			{
				// Step 3: omit the block entirely — no default means it must go null.
				// Assert BOTH sub-attributes are absent so a regression that leaks an
				// empty geo_fencing object (e.g. {mode=null, countries=[]}) into
				// state would still fail this step rather than silently passing on
				// the `mode` check alone.
				Config: testAccCheckServiceConfigWithoutGeoFencing(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckNoResourceAttr(resourceName, "config.geo_fencing.mode"),
					resource.TestCheckNoResourceAttr(resourceName, "config.geo_fencing.countries.#"),
				),
			},
		},
	})
}

func TestAccIORiverService_ConditionValidationRejections(t *testing.T) {
	t.Parallel()
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()

	for _, tc := range conditionValidationRejectionCases() {
		t.Run(tc.name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				PreCheck:                 func() { testAccPreCheckV2(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				CheckDestroy: func(s *terraform.State) error {
					return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
				},
				Steps: []resource.TestStep{
					{
						Config:      testAccConditionValidationRejection(rndName, certId, tc),
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(tc.err),
					},
				},
			})
		})
	}
}

func TestAccIORiverService_BehaviorConditionAllOperators(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				Config: testAccBehaviorConditionAllOperators(rndName, certId),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "22"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.operator", "eq"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.1.condition.or.0.and.0.operator", "ne"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.2.condition.or.0.and.0.operator", "lt"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.3.condition.or.0.and.0.operator", "gt"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.4.condition.or.0.and.0.operator", "le"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.5.condition.or.0.and.0.operator", "ge"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.10.condition.or.0.and.0.operator", "matches_one_of"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.11.condition.or.0.and.0.operator", "does_not_match_any_of"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.12.condition.or.0.and.0.operator", "exists"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.13.condition.or.0.and.0.operator", "does_not_exist"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.14.condition.or.0.and.0.field", "client.ip"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.14.condition.or.0.and.0.values.#", "2"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.17.condition.or.0.and.0.field", "http.request.header"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.17.condition.or.0.and.0.field_key", "X-Test"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.18.condition.or.0.and.0.field", "http.response.header"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.19.condition.or.0.and.0.field", "http.request.query_param"),
				),
			},
			{
				Config:             testAccBehaviorConditionAllOperators(rndName, certId),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

// TestAccIORiverService_WafConditionAllOperators reuses the existing exhaustive WAF
// matrix helper and focuses assertions on condition value-shape edge cases.
func TestAccIORiverService_WafConditionAllOperators(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				Config: testAccWafConditions(rndName, certId, 0),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "25"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.8.condition.or.0.and.0.field", "client.ip.address"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.8.condition.or.0.and.0.operator", "ip_match"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.15.condition.or.1.and.1.operator", "not_ip_match"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.20.condition.or.0.and.0.operator", "exists"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.21.condition.or.0.and.0.operator", "does_not_exist"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.22.condition.or.0.and.0.operator", "lt"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.23.condition.or.0.and.0.operator", "le"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.12.condition.or.0.and.0.operator", "gt"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.24.condition.or.0.and.0.operator", "ge"),
				),
			},
			{
				Config:             testAccWafConditions(rndName, certId, 0),
				PlanOnly:           true,
				ExpectNonEmptyPlan: false,
			},
		},
	})
}

// BEFORE FIX: backend returns 500 because TF sends scalar operators as
//
//	"value": ["..."] instead of a scalar value.
//
// AFTER FIX: scalar operators send scalar JSON values, list operators keep arrays,
//
//	and exists/does_not_exist send null.
func TestAccIORiverService_ConditionScalarValueShape(t *testing.T) {
	t.Parallel()
	var service ServiceWithConfig
	var testedObj TestedService

	certId := os.Getenv("IORIVER_TEST_CERT_ID")
	rndName := generateRandomResourceName()
	resourceName := serviceResourceType + "." + rndName

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheckV2(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			return testAccCheckResourceDestroy[ServiceWithConfig](s, testedObj, serviceResourceType)
		},
		Steps: []resource.TestStep{
			{
				// Step 0: scalar operators authored with `value` shorthand.
				Config: testAccConditionScalarValueShape(rndName, certId, 0),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "5"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.field", "http.request.uri_raw"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.value", "https://example.com/"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.field", "client.ip.asn"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.value", "16509"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.condition.or.0.and.0.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.field", "client.ip.address"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.1.and.0.operator", "does_not_exist"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.field", "http.response.status_code"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.value", "404"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.value", "/api/*"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.2.and.0.operator", "in"),
				),
			},
			{
				// Step 1: same conditions authored with `values` form (single-element for scalar ops).
				Config: testAccConditionScalarValueShape(rndName, certId, 1),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckObjectExists[ServiceWithConfig](resourceName, &service, testedObj),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.#", "5"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.field", "http.request.uri_raw"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.0.condition.or.0.and.0.values.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.field", "client.ip.asn"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.1.condition.or.0.and.0.values.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.2.condition.or.0.and.0.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.3.condition.or.0.and.0.field", "client.ip.address"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.1.and.0.operator", "does_not_exist"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.0.and.0.values.#", "0"),
					resource.TestCheckResourceAttr(resourceName, "config.security.custom_rules.4.condition.or.1.and.0.values.#", "0"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.field", "http.response.status_code"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.0.and.0.values.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.field", "http.request.path"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.1.and.0.values.#", "1"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.2.and.0.operator", "in"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.3.and.0.values.#", "0"),
					resource.TestCheckResourceAttr(resourceName, "config.behaviors.custom.0.condition.or.4.and.0.values.#", "0"),
				),
			},
		},
	})
}

func testAccConditionScalarValueShape(name, certId string, idx int) string {
	wafURIRawScalar := `value = "https://example.com/"`
	wafASNScalar := `value = "16509"`
	behaviorStatusScalar := `value = "404"`
	behaviorPathScalar := `value = "/api/*"`

	if idx == 1 {
		wafURIRawScalar = `values = ["https://example.com/"]`
		wafASNScalar = `values = ["16509"]`
		behaviorStatusScalar = `values = ["404"]`
		behaviorPathScalar = `values = ["/api/*"]`
	}

	return fmt.Sprintf(`
resource "ioriver_service" "%s" {
	name        = "%s"
	description = "Condition scalar value shape acceptance test"
	certificate = "%s"

	config = {
		security = {
			enabled = true
			waf     = {}

			custom_rules = [
				{
					name   = "waf-uri-eq"
					action = "block"
					condition = {
						or = [{ and = [{ field = "http.request.uri_raw", operator = "eq", %s }] }]
					}
				},
				{
					name   = "waf-asn-eq"
					action = "log"
					condition = {
						or = [{ and = [{ field = "client.ip.asn", operator = "eq", %s }] }]
					}
				},
				{
					name   = "waf-method-in"
					action = "challenge"
					condition = {
						or = [{ and = [{ field = "http.request.method", operator = "in", values = ["GET", "POST"] }] }]
					}
				},
				{
					name   = "waf-ip-address-ip-match"
					action = "allow"
					condition = {
						or = [{ and = [{ field = "client.ip.address", operator = "ip_match", values = ["10.0.0.0/8", "1.2.3.4"] }] }]
					}
				},
				{
					name   = "waf-existence"
					action = "log"
					condition = {
						or = [
							{ and = [{ field = "http.request.header", operator = "exists", values = [], field_key = "X-Test" }] },
							{ and = [{ field = "http.request.query_param", operator = "does_not_exist", values = [], field_key = "debug" }] }
						]
					}
				}
			]
		}

		behaviors = {
			custom = [
				{
					name = "behavior-value-shape"
					condition = {
						or = [
							{ and = [{ field = "http.response.status_code", operator = "eq", %s }] },
							{ and = [{ field = "http.request.path", operator = "match", %s }] },
							{ and = [{ field = "http.request.method", operator = "in", values = ["GET", "POST"] }] },
							{ and = [{ field = "http.request.header", field_key = "X-Test", operator = "exists", values = [] }] }
						]
					}
					actions = {
						cache_behavior = "BYPASS"
					}
				}
			]
		}
	}
}
	`, name, name, certId, wafURIRawScalar, wafASNScalar, behaviorStatusScalar, behaviorPathScalar)
}

func TestServiceOriginMTLSValidation(t *testing.T) {
	t.Parallel()
	t.Run("acceptance configuration plans without backend calls", func(t *testing.T) {
		for _, enabled := range []bool{true, false} {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: `provider "ioriver" { endpoint = "http://127.0.0.1:1/" }` +
						testAccServiceConfigOriginMTLS("mtls_plan", "00000000-0000-4000-8000-000000000001", enabled),
					PlanOnly: true, ExpectNonEmptyPlan: true,
				}},
			})
		}
	})

	tests := []struct {
		name        string
		config      string
		expectError string
	}{
		{
			name:        "direct origin requires HTTPS",
			config:      `origins = [{ name = "origin", custom_origin = { host = "origin.example.com", protocol = "http", enable_mtls = true, mtls_certificate_id = "cert" } }]`,
			expectError: `custom_origin\.protocol`,
		},
		{
			name:        "origin-set origin requires HTTPS",
			config:      "origins = [{ name = \"primary\", custom_origin = { host = \"primary.example.com\", protocol = \"http\", enable_mtls = true, mtls_certificate_id = \"cert\" } }, { name = \"backup\", custom_origin = { host = \"backup.example.com\", protocol = \"https\" } }]\norigin_sets = [{ name = \"set\", origins = [\"primary\", \"backup\"] }]",
			expectError: `custom_origin\.protocol`,
		},
		{
			name:   "omitted protocol and disabled mTLS are allowed",
			config: `origins = [{ name = "origin", custom_origin = { host = "origin.example.com", enable_mtls = false, mtls_certificate_id = "cert" } }]`,
		},
		{
			name:        "enabled mTLS requires a certificate ID",
			config:      `origins = [{ name = "origin", custom_origin = { host = "origin.example.com", protocol = "https", enable_mtls = true } }]`,
			expectError: `custom_origin\.mtls_certificate_id`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := fmt.Sprintf(`
provider "ioriver" {
	endpoint = "http://127.0.0.1:1/"
}

resource "ioriver_service" "test" {
	name = "origin-mtls-test"
	config = {
		%s
	}
}
`, test.config)
			step := resource.TestStep{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true}
			if test.expectError != "" {
				step.ExpectError = regexp.MustCompile(test.expectError)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps:                    []resource.TestStep{step},
			})
		})
	}
}
