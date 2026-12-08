package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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
			headers := make(chan http.Header, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Clone()
				if r.URL.Path == "/v1/async_task_by_id/42/" {
					fmt.Fprint(w, `{"id":42,"status":"COMPLETED"}`)
					return
				}
				w.Header().Set("x-background-task-id", "42")
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()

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
					"endpoint": tftypes.NewValue(tftypes.String, server.URL+"/"),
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
			if _, err := ioriver.Get[map[string]interface{}](client, "services/"); err != nil {
				t.Fatalf("API request: %v", err)
			}
			for i := 0; i < 2; i++ {
				h := <-headers
				if got := h.Get("User-Agent"); got != tc.want {
					t.Errorf("User-Agent = %q, want %q", got, tc.want)
				}
				if got := h.Get("X-Terraform-Version"); got != tc.version {
					t.Errorf("X-Terraform-Version = %q, want %q", got, tc.version)
				}
				if got := h.Get("Authorization"); got != "token test-token" {
					t.Errorf("Authorization = %q", got)
				}
			}
		})
	}
}
