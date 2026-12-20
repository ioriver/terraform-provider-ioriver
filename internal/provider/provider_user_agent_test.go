package provider

import (
	"context"
	"testing"

	frameworkprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	ioriver "github.com/ioriver/ioriver-go"
)

func TestProviderUserAgent(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    string
	}{
		{version: "1.234", want: "IO River Terraform provider v1.234"},
		{version: "v1.234", want: "IO River Terraform provider v1.234"},
		{version: "dev", want: "IO River Terraform provider vdev"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			const endpoint = "https://manage.example.invalid/api/"
			p := &IORiverProvider{version: tc.version}
			var schemaResp frameworkprovider.SchemaResponse
			p.Schema(context.Background(), frameworkprovider.SchemaRequest{}, &schemaResp)
			object := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
				"endpoint": tftypes.String,
				"token":    tftypes.String,
			}}
			req := frameworkprovider.ConfigureRequest{Config: tfsdk.Config{
				Schema: schemaResp.Schema,
				Raw: tftypes.NewValue(object, map[string]tftypes.Value{
					"endpoint": tftypes.NewValue(tftypes.String, endpoint),
					"token":    tftypes.NewValue(tftypes.String, "test-token"),
				}),
			}}
			var resp frameworkprovider.ConfigureResponse
			p.Configure(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("configure provider: %v", resp.Diagnostics)
			}
			client, ok := resp.ResourceData.(*ioriver.IORiverClient)
			if !ok {
				t.Fatalf("unexpected resource client: %T", resp.ResourceData)
			}
			if resp.DataSourceData != client {
				t.Fatal("data sources and resources use different clients")
			}
			if client.UserAgent != tc.want || client.TerraformVersion != tc.version {
				t.Errorf("client User-Agent and Terraform version = (%q, %q), want (%q, %q)",
					client.UserAgent, client.TerraformVersion, tc.want, tc.version)
			}
			if client.EndpointUrl != endpoint || client.Token != "test-token" {
				t.Error("client did not receive configured endpoint and token")
			}
		})
	}
}
