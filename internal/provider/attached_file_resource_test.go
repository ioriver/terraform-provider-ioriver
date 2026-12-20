package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	ioriver "github.com/ioriver/ioriver-go"
)

const (
	attachedFileResourceType  = "ioriver_attached_file"
	attachedFileTestPrefix    = "<!-- ioriver-terraform-acceptance-test:"
	attachedFileTestPrefixEnd = " -->"
)

func init() {
	resource.AddTestSweepers(attachedFileResourceType, &resource.Sweeper{
		Name: attachedFileResourceType,
		F: func(_ string) error {
			client, err := sharedClient()
			if err != nil {
				return fmt.Errorf("create attachment sweeper client: %w", err)
			}
			return sweepTestAttachedFiles(client)
		},
		Dependencies: []string{"ioriver_service"},
	})
}

func sweepTestAttachedFiles(client *ioriver.IORiverClient) error {
	files, err := ioriver.List[ioriver.AttachedFile](client, "attached-files/")
	if err != nil {
		return fmt.Errorf("list attachments for sweeping: %w", err)
	}
	for _, entry := range files {
		if entry.ID == "" {
			return errors.New("list attachments for sweeping: attachment has empty ID")
		}
		file, err := client.GetAttachedFile(entry.ID)
		if err != nil {
			return fmt.Errorf("read attachment %s for sweeping: %w", entry.ID, err)
		}
		if !strings.HasPrefix(file.Contents, attachedFileTestPrefix) {
			continue
		}
		if err := (AttachedFileResource{}).delete(context.Background(), client, entry.ID); err != nil {
			return fmt.Errorf("sweep test attachment %s: %w", entry.ID, err)
		}
	}
	return nil
}

func attachedFileAcceptanceContents(name string) string {
	return attachedFileTestPrefix + name + attachedFileTestPrefixEnd + "\n<html><body>Terraform acceptance test</body></html>"
}

func attachedFileAcceptanceConfig(contents string) string {
	return fmt.Sprintf(`
resource "ioriver_attached_file" "test" {
  file_type = %q
  contents = %q
}
`, attachedFileTypeCustomResponseBody, contents)
}

func TestAccIORiverAttachedFile(t *testing.T) {
	t.Parallel()
	name := generateRandomResourceName()
	initial := attachedFileAcceptanceContents(name)
	replacement := attachedFileAcceptanceContents(name + "-replacement")
	resourceName := attachedFileResourceType + ".test"
	check := func(contents string) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(resourceName, "file_type", attachedFileTypeCustomResponseBody),
			resource.TestCheckResourceAttr(resourceName, "contents", contents),
			func(state *terraform.State) error {
				rs, ok := state.RootModule().Resources[resourceName]
				if !ok || rs.Primary.ID == "" {
					return fmt.Errorf("%s missing from state or has empty ID", resourceName)
				}
				file, err := testAccClient.GetAttachedFile(rs.Primary.ID)
				if err != nil {
					return fmt.Errorf("read attachment %s: %w", rs.Primary.ID, err)
				}
				if file.ID != rs.Primary.ID ||
					(file.FileType != attachedFileBackendTypeHTML && file.FileType != attachedFileTypeCustomResponseBody) ||
					file.Contents != contents {
					return fmt.Errorf("attachment %s returned unexpected ID, type, or contents", rs.Primary.ID)
				}
				return nil
			},
		)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreEnvVariable(t, "IORIVER_API_TOKEN") },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(state *terraform.State) error {
			for _, rs := range state.RootModule().Resources {
				if rs.Type != attachedFileResourceType || rs.Primary.ID == "" {
					continue
				}
				_, err := testAccClient.GetAttachedFile(rs.Primary.ID)
				var apiErr *ioriver.APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
					return fmt.Errorf("attachment %s was not confirmed deleted: %v", rs.Primary.ID, err)
				}
				if err := (AttachedFileResource{}).delete(context.Background(), testAccClient, rs.Primary.ID); err != nil {
					return fmt.Errorf("delete already removed attachment %s: %w", rs.Primary.ID, err)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: attachedFileAcceptanceConfig(initial), Check: check(initial)},
			{ResourceName: resourceName, ImportState: true, ImportStateVerify: true},
			{
				Config: attachedFileAcceptanceConfig(replacement),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(resourceName, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: check(replacement),
			},
			{Config: attachedFileAcceptanceConfig(replacement), PlanOnly: true},
		},
	})
}

func TestAttachedFileTypeTranslation(t *testing.T) {
	r := AttachedFileResource{}
	ctx := context.Background()
	t.Run("write_custom_response_body", func(t *testing.T) {
		const contents = "<html>blocked</html>"
		obj, err := r.resourceToObj(ctx, AttachedFileResourceModel{
			FileType: types.StringValue(attachedFileTypeCustomResponseBody),
			Contents: types.StringValue(contents),
		})
		if err != nil {
			t.Fatal(err)
		}
		file, ok := obj.(ioriver.AttachedFile)
		if !ok || file.FileType != attachedFileBackendTypeHTML || file.Contents != contents {
			t.Fatalf("unexpected attachment payload: %#v", obj)
		}
	})
	for _, fileType := range []string{attachedFileBackendTypeHTML, attachedFileTypeCustomResponseBody} {
		t.Run("read_"+fileType, func(t *testing.T) {
			model, err := r.objToResource(ctx, &ioriver.AttachedFile{
				ID: "file-id", FileType: fileType, Contents: "body",
			}, AttachedFileResourceModel{})
			if err != nil {
				t.Fatal(err)
			}
			if got := model.(AttachedFileResourceModel).FileType.ValueString(); got != attachedFileTypeCustomResponseBody {
				t.Fatalf("file type = %q, want %q", got, attachedFileTypeCustomResponseBody)
			}
		})
	}
	t.Run("unsupported_backend_type", func(t *testing.T) {
		_, err := r.objToResource(ctx, &ioriver.AttachedFile{ID: "file-id", FileType: "other"}, AttachedFileResourceModel{})
		if err == nil || !strings.Contains(err.Error(), "unsupported backend type") {
			t.Fatalf("expected unsupported backend type error, got %v", err)
		}
	})
	t.Run("unsupported_config_type", func(t *testing.T) {
		_, err := r.resourceToObj(ctx, AttachedFileResourceModel{FileType: types.StringValue("HTML")})
		if err == nil || !strings.Contains(err.Error(), "unsupported attachment type") {
			t.Fatalf("expected unsupported attachment type error, got %v", err)
		}
	})
}

func TestAttachedFileTerraformRejectsLegacyType(t *testing.T) {
	config := `resource "ioriver_attached_file" "test" {
  file_type = "HTML"
  contents = "body"
}`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      config,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`custom_response_body`),
		}},
	})
}

func TestAttachedFileResourcePreservesConfiguredWhitespace(t *testing.T) {
	r := AttachedFileResource{}
	prior := AttachedFileResourceModel{
		Contents: types.StringValue("<html>blocked</html>\n"),
	}

	raw := &ioriver.AttachedFile{ID: "file-id", FileType: "HTML", Contents: "<html>blocked</html>"}
	model, err := r.objToResource(context.Background(), raw, prior)
	if err != nil {
		t.Fatal(err)
	}
	if !model.(AttachedFileResourceModel).Contents.Equal(prior.Contents) {
		t.Fatal("configured trailing newline was lost")
	}
	raw.Contents = "<html>changed externally</html>"
	model, err = r.objToResource(context.Background(), raw, prior)
	if err != nil {
		t.Fatal(err)
	}
	if model.(AttachedFileResourceModel).Contents.ValueString() != raw.Contents {
		t.Fatal("external content drift was hidden")
	}
}

func TestAttachedFileContentsRequireReplace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		before  types.String
		after   types.String
		replace bool
	}{
		{"unchanged", types.StringValue("body"), types.StringValue("body"), false},
		{"outer whitespace", types.StringValue("body\n"), types.StringValue(" body "), false},
		{"content change", types.StringValue("body"), types.StringValue("new body"), true},
		{"unknown content", types.StringValue("body"), types.StringUnknown(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp stringplanmodifier.RequiresReplaceIfFuncResponse
			attachedFileContentsRequireReplace(context.Background(), planmodifier.StringRequest{
				StateValue: tc.before, PlanValue: tc.after,
			}, &resp)
			if resp.RequiresReplace != tc.replace {
				t.Fatalf("expected replacement=%t, got %t", tc.replace, resp.RequiresReplace)
			}
		})
	}
}
