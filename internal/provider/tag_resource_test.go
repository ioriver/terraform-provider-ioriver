package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	ioriver "github.com/ioriver/ioriver-go"
)

const (
	tagTestResource   = "ioriver_tag.test"
	tagTestNamePrefix = "tf-test-tag-"
	testTagUUID       = "826c5d31-03e1-4ad0-9e7a-19d6b12a7301"
)

func init() {
	resource.AddTestSweepers("ioriver_tag", &resource.Sweeper{
		Name: "ioriver_tag",
		F: func(region string) error {
			client, err := sharedClient()
			if err != nil {
				return err
			}
			tags, err := client.ListTags()
			if err != nil {
				return err
			}
			for _, tag := range tags {
				if strings.HasPrefix(tag.Name, tagTestNamePrefix) {
					if err := client.DeleteTag(tag.Id); err != nil {
						return fmt.Errorf("delete test tag %s: %w", tag.Id, err)
					}
				}
			}
			return nil
		},
	})
}

func TestAccIORiverTag_Basic(t *testing.T) {
	name := tagTestNamePrefix + generateRandomResourceName()
	serviceID := os.Getenv("IORIVER_TEST_SERVICE_ID")
	config := func(name, attributes string) string {
		return fmt.Sprintf("resource \"ioriver_tag\" \"test\" {\nname = %q\n%s\n}", name, attributes)
	}
	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			testAccPreEnvVariable(t, "IORIVER_API_TOKEN")
			testAccPreEnvVariable(t, "IORIVER_TEST_SERVICE_ID")
		},
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(state *terraform.State) error {
			for _, rs := range state.RootModule().Resources {
				if rs.Type != "ioriver_tag" {
					continue
				}
				_, err := testAccClient.GetTag(rs.Primary.ID)
				var apiErr *ioriver.APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
					return fmt.Errorf("tag %s was not confirmed deleted: %v", rs.Primary.ID, err)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: config(name, fmt.Sprintf("services = [%q]", serviceID)), Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(tagTestResource, "name", name),
				resource.TestCheckResourceAttr(tagTestResource, "color", "gray"),
				resource.TestCheckTypeSetElemAttr(tagTestResource, "services.*", serviceID),
			)},
			{ResourceName: tagTestResource, ImportState: true, ImportStateVerify: true},
			{Config: config(name+"-renamed", "color = \"purple\"\nservices = []"), Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(tagTestResource, "name", name+"-renamed"),
				resource.TestCheckResourceAttr(tagTestResource, "color", "purple"),
				resource.TestCheckResourceAttr(tagTestResource, "services.#", "0"),
			)},
			{Config: config(name, fmt.Sprintf("services = [%q]", serviceID))},
			{Config: config(name, ""), Check: resource.TestCheckResourceAttr(tagTestResource, "services.#", "0")},
		},
	})
}

func TestTagColorTranslation(t *testing.T) {
	colors := []struct{ name, hex string }{
		{"green", "#0AA636"}, {"blue", "#0065FF"}, {"purple", "#8232D6"},
		{"orange", "#D6781A"}, {"red", "#D63838"}, {"turquoise", "#1AA0C8"}, {"gray", "#5A697A"},
	}
	for _, color := range colors {
		t.Run(color.name, func(t *testing.T) {
			got, err := tagColorToAPI(color.name)
			if err != nil || got != color.hex {
				t.Fatalf("tagColorToAPI(%q) = %q, %v; want %q", color.name, got, err, color.hex)
			}
			for _, value := range []string{color.hex, strings.ToLower(color.hex)} {
				got, err := tagColorFromAPI(value)
				if err != nil || got != color.name {
					t.Fatalf("tagColorFromAPI(%q) = %q, %v; want %q", value, got, err, color.name)
				}
			}
		})
	}
	if _, err := tagColorToAPI("black"); err == nil {
		t.Fatal("unsupported Terraform color must fail")
	}
	if _, err := tagColorFromAPI("#000000"); err == nil {
		t.Fatal("unsupported backend color must fail")
	}
}

func TestDiffTagServices(t *testing.T) {
	cases := []struct {
		name             string
		desired, current []string
		add, remove      []string
	}{
		{"empty", nil, nil, nil, nil},
		{"unchanged", []string{"b", "a"}, []string{"a", "b"}, nil, nil},
		{"replace", []string{"c", "a"}, []string{"b", "a"}, []string{"c"}, []string{"b"}},
		{"clear", nil, []string{"b", "a"}, nil, []string{"a", "b"}},
		{"add sorted", []string{"c", "a", "b"}, nil, []string{"a", "b", "c"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			add, remove := diffTagServices(tc.desired, tc.current)
			if !reflect.DeepEqual(add, tc.add) || !reflect.DeepEqual(remove, tc.remove) {
				t.Fatalf("got add=%v remove=%v; want add=%v remove=%v", add, remove, tc.add, tc.remove)
			}
		})
	}
}

func tagResourceTestState(t *testing.T, data TagResourceModel) tfsdk.State {
	t.Helper()
	var schemaResp frameworkresource.SchemaResponse
	(&TagResource{}).Schema(context.Background(), frameworkresource.SchemaRequest{}, &schemaResp)
	state := tfsdk.State{Schema: schemaResp.Schema}
	if diags := state.Set(context.Background(), &data); diags.HasError() {
		t.Fatal(diags)
	}
	return state
}

func tagResourceTestModel(name string, ids ...string) TagResourceModel {
	values := make([]attr.Value, len(ids))
	for i, id := range ids {
		values[i] = types.StringValue(id)
	}
	return TagResourceModel{
		Id: types.StringValue(testTagUUID), Name: types.StringValue(name),
		Color: types.StringValue("gray"), Services: types.SetValueMust(types.StringType, values),
	}
}

func TestTagConversionRejectsUnsupportedColor(t *testing.T) {
	obj := &TagWithServices{Tag: ioriver.Tag{Id: testTagUUID, Name: "prod", Color: "#000000"}}
	if _, err := (TagResource{}).objToResource(context.Background(), obj, tagResourceTestModel("prod")); err == nil {
		t.Fatal("conversion must reject unsupported colors")
	}
}

func TestTagResourceToObjHandlesNullAndUnknownServices(t *testing.T) {
	for name, services := range map[string]types.Set{
		"null":    types.SetNull(types.StringType),
		"unknown": types.SetUnknown(types.StringType),
	} {
		t.Run(name, func(t *testing.T) {
			model := tagResourceTestModel("prod")
			model.Services = services
			obj, err := (TagResource{}).resourceToObj(context.Background(), model)
			if err != nil {
				t.Fatalf("convert tag with %s services: %v", name, err)
			}
			if got := obj.(TagWithServices).Services; len(got) != 0 {
				t.Fatalf("services = %v; want no memberships for %s set", got, name)
			}
		})
	}
}

func TestTagImportPassthrough(t *testing.T) {
	for _, id := range []string{testTagUUID, "backend-validates-this-id"} {
		t.Run(id, func(t *testing.T) {
			state := tagResourceTestState(t, tagResourceTestModel(""))
			resp := frameworkresource.ImportStateResponse{State: state}
			(&TagResource{}).ImportState(context.Background(), frameworkresource.ImportStateRequest{ID: id}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected import diagnostics: %v", resp.Diagnostics)
			}
			var actual string
			if diags := resp.State.GetAttribute(context.Background(), path.Root("id"), &actual); diags.HasError() {
				t.Fatal(diags)
			}
			if actual != id {
				t.Fatalf("import ID got %q; want %q", actual, id)
			}
		})
	}
}

func TestTagTerraformValidation(t *testing.T) {
	for _, tc := range []struct {
		name, attributes, message string
	}{
		{"empty name", `name = ""`, "length must be"},
		{"long name", fmt.Sprintf(`name = %q`, strings.Repeat("x", 256)), "length must be"},
		{"invalid color case", `name = "prod"` + "\n" + `color = "Red"`, "must be one of"},
		{"raw hex color", `name = "prod"` + "\n" + `color = "#D63838"`, "must be one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: `provider "ioriver" { endpoint = "offline://no-api/" }` +
						"\nresource \"ioriver_tag\" \"test\" {\n" + tc.attributes + "\n}",
					PlanOnly: true, ExpectError: regexp.MustCompile(tc.message),
				}},
			})
		})
	}
}
