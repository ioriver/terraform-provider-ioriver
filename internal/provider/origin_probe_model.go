package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type OriginProbeModel struct {
	Uuid                  types.String `tfsdk:"uuid"`
	Name                  types.String `tfsdk:"name"`
	Path                  types.String `tfsdk:"path"`
	HostHeaderOverride    types.String `tfsdk:"host_header_override"`
	IntervalSeconds       types.Int64  `tfsdk:"interval_seconds"`
	TimeoutMs             types.Int64  `tfsdk:"timeout_ms"`
	ExpectedStatusCodes   types.Set    `tfsdk:"expected_status_codes"`
	Method                types.String `tfsdk:"method"`
	NumFailuresToFailover types.Int64  `tfsdk:"num_failures_to_failover"`
	NumSuccessesToRecover types.Int64  `tfsdk:"num_successes_to_recover"`
}

func (p OriginProbeModel) GetName() string {
	return p.Name.ValueString()
}

// ValidateOriginProbeModel validates one origin probe.
func ValidateOriginProbeModel(probe OriginProbeModel, index int) []string {
	var errs []string
	name := probe.Name.ValueString()
	if !probe.IntervalSeconds.IsUnknown() && !probe.TimeoutMs.IsUnknown() &&
		probe.IntervalSeconds.ValueInt64()*1000 <= probe.TimeoutMs.ValueInt64() {
		errs = append(errs, fmt.Sprintf(
			"origin_probes[%d] (%q) must have interval_seconds * 1000 greater than timeout_ms",
			index, name,
		))
	}
	return errs
}

// ValidateOriginProbesModel validates probe names and timing, and returns the
// probe name set for cross-reference validation by origin sets.
func ValidateOriginProbesModel(probes []OriginProbeModel) (map[string]struct{}, []string) {
	names := make(map[string]struct{})
	var errs []string
	reported := make(map[string]bool)

	for i, probe := range probes {
		name := probe.Name.ValueString()
		if name != "" {
			if _, exists := names[name]; exists && !reported[name] {
				errs = append(errs, fmt.Sprintf("origin_probes contains duplicate name %q", name))
				reported[name] = true
			}
			names[name] = struct{}{}
		}
		errs = append(errs, ValidateOriginProbeModel(probe, i)...)
	}
	return names, errs
}

func OriginProbeAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"uuid":                     types.StringType,
		"name":                     types.StringType,
		"path":                     types.StringType,
		"host_header_override":     types.StringType,
		"interval_seconds":         types.Int64Type,
		"timeout_ms":               types.Int64Type,
		"expected_status_codes":    types.SetType{ElemType: types.Int64Type},
		"method":                   types.StringType,
		"num_failures_to_failover": types.Int64Type,
		"num_successes_to_recover": types.Int64Type,
	}
}

func OriginProbeAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"uuid":                 schema.StringAttribute{Computed: true, MarkdownDescription: "Origin probe UUID"},
		"name":                 schema.StringAttribute{Required: true, MarkdownDescription: "Origin probe name"},
		"path":                 schema.StringAttribute{Required: true, MarkdownDescription: "HTTP path requested by the probe"},
		"host_header_override": schema.StringAttribute{Optional: true, MarkdownDescription: "Host header sent by the probe"},
		"interval_seconds": schema.Int64Attribute{
			Optional: true, Computed: true, Default: int64default.StaticInt64(10),
		},
		"timeout_ms": schema.Int64Attribute{
			Optional: true, Computed: true, Default: int64default.StaticInt64(5000),
		},
		"expected_status_codes": schema.SetAttribute{
			Optional: true, Computed: true, ElementType: types.Int64Type,
		},
		"method": schema.StringAttribute{
			Optional: true, Computed: true, Default: stringdefault.StaticString("GET"),
		},
		"num_failures_to_failover": schema.Int64Attribute{
			Optional: true, Computed: true, Default: int64default.StaticInt64(3),
		},
		"num_successes_to_recover": schema.Int64Attribute{
			Optional: true, Computed: true, Default: int64default.StaticInt64(30),
		},
	}
}

func OriginProbesToMap(ctx context.Context, probes *[]OriginProbeModel, updateTransformCtx *ServiceTransformContext) ([]interface{}, error) {
	result := []interface{}{}
	if probes == nil {
		return result, nil
	}
	names := map[string]string{}
	order := []string{}
	for i := range *probes {
		p := &(*probes)[i]
		if p.Uuid.IsNull() || p.Uuid.IsUnknown() || p.Uuid.ValueString() == "" {
			p.Uuid = types.StringValue(GenerateUUID())
		}
		m := map[string]interface{}{
			"uuid":                     p.Uuid.ValueString(),
			"name":                     p.Name.ValueString(),
			"path":                     p.Path.ValueString(),
			"interval_seconds":         p.IntervalSeconds.ValueInt64(),
			"timeout_ms":               p.TimeoutMs.ValueInt64(),
			"method":                   p.Method.ValueString(),
			"num_failures_to_failover": p.NumFailuresToFailover.ValueInt64(),
			"num_successes_to_recover": p.NumSuccessesToRecover.ValueInt64(),
		}
		if !p.HostHeaderOverride.IsNull() && !p.HostHeaderOverride.IsUnknown() {
			m["host_header_override"] = p.HostHeaderOverride.ValueString()
		}
		codes := []interface{}{}
		if !p.ExpectedStatusCodes.IsNull() && !p.ExpectedStatusCodes.IsUnknown() {
			for _, v := range p.ExpectedStatusCodes.Elements() {
				if n, ok := v.(types.Int64); ok {
					codes = append(codes, n.ValueInt64())
				}
			}
		}
		m["expected_status_codes"] = codes
		result = append(result, m)
		names[p.Name.ValueString()] = p.Uuid.ValueString()
		order = append(order, p.Name.ValueString())
	}
	if updateTransformCtx != nil {
		updateTransformCtx.OriginProbeNamesToUUIDs = names
		updateTransformCtx.DesiredOriginProbeOrder = order
	}
	return result, nil
}

func OriginProbesFromMap(ctx context.Context, raw []interface{}, updateTransformCtx *ServiceTransformContext) ([]OriginProbeModel, error) {
	models := []OriginProbeModel{}
	names := map[string]string{}
	for _, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		p := OriginProbeModel{}
		if uuid, ok := m["uuid"].(string); ok {
			p.Uuid = types.StringValue(uuid)
		}
		if name, ok := m["name"].(string); ok {
			p.Name = types.StringValue(name)
			names[name] = p.Uuid.ValueString()
		}
		if path, ok := m["path"].(string); ok {
			p.Path = types.StringValue(path)
		}
		if host, ok := m["host_header_override"].(string); ok {
			p.HostHeaderOverride = types.StringValue(host)
		} else {
			p.HostHeaderOverride = types.StringNull()
		}
		p.IntervalSeconds = int64FromMapDefault(m, "interval_seconds", 10)
		p.TimeoutMs = int64FromMapDefault(m, "timeout_ms", 5000)
		p.Method = stringFromMapDefault(m, "method", "GET")
		p.NumFailuresToFailover = int64FromMapDefault(m, "num_failures_to_failover", 3)
		p.NumSuccessesToRecover = int64FromMapDefault(m, "num_successes_to_recover", 30)
		p.ExpectedStatusCodes = types.SetValueMust(types.Int64Type, []attr.Value{})
		if rawCodes, ok := m["expected_status_codes"].([]interface{}); ok {
			values := []attr.Value{}
			for _, rawCode := range rawCodes {
				switch code := rawCode.(type) {
				case float64:
					values = append(values, types.Int64Value(int64(code)))
				case int64:
					values = append(values, types.Int64Value(code))
				}
			}
			p.ExpectedStatusCodes = types.SetValueMust(types.Int64Type, values)
		}
		models = append(models, p)
	}
	reordered := alignItems(models, func() []string {
		if updateTransformCtx != nil {
			return updateTransformCtx.DesiredOriginProbeOrder
		}
		return nil
	}())
	if updateTransformCtx != nil {
		updateTransformCtx.OriginProbeNamesToUUIDs = names
		updateTransformCtx.DesiredOriginProbeOrder = probeNames(reordered)
	}
	return reordered, nil
}

func probeNames(probes []OriginProbeModel) []string {
	names := make([]string, 0, len(probes))
	for _, p := range probes {
		names = append(names, p.Name.ValueString())
	}
	return names
}

func int64FromMapDefault(m map[string]interface{}, key string, defaultValue int64) types.Int64 {
	switch v := m[key].(type) {
	case float64:
		return types.Int64Value(int64(v))
	case int64:
		return types.Int64Value(v)
	default:
		return types.Int64Value(defaultValue)
	}
}

func stringFromMapDefault(m map[string]interface{}, key, defaultValue string) types.String {
	if v, ok := m[key].(string); ok {
		return types.StringValue(v)
	}
	return types.StringValue(defaultValue)
}
