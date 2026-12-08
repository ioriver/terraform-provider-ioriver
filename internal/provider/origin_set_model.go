package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// OriginSetModel is the TF model for an origin set.
type OriginSetModel struct {
	Uuid                    types.String `tfsdk:"uuid"`
	Name                    types.String `tfsdk:"name"`
	FailoverResponseCodes   types.List   `tfsdk:"failover_response_codes"`
	FailoverOnTrafficErrors types.Bool   `tfsdk:"failover_on_traffic_errors"`
	FailoverOnProbeError    types.Bool   `tfsdk:"failover_on_probe_error"`
	Probe                   types.String `tfsdk:"probe"`
	Origins                 types.List   `tfsdk:"origins"`
}

func (o OriginSetModel) GetName() string {
	return o.Name.ValueString()
}

// ValidateOriginSetModel validates origin-set-specific constraints.
func ValidateOriginSetModel(ctx context.Context, set OriginSetModel, index int, topOrigins []OriginModel, probeNames map[string]struct{}) []string {
	var errs []string
	name := set.Name.ValueString()

	originNames := []string{}
	if !set.Origins.IsNull() && !set.Origins.IsUnknown() {
		if diags := set.Origins.ElementsAs(ctx, &originNames, false); diags.HasError() {
			errs = append(errs, fmt.Sprintf("origin_sets[%d] (%q) contains invalid origin references", index, name))
		}
	}

	if len(originNames) != 2 {
		errs = append(errs, fmt.Sprintf(
			"origin_sets[%d] (%q) must have exactly 2 origins for failover, but has %d",
			index, name, len(originNames),
		))
	}

	topByName := make(map[string]OriginModel)
	for i := range topOrigins {
		topByName[topOrigins[i].Name.ValueString()] = topOrigins[i]
	}

	seen := make(map[string]struct{})
	enabled := 0
	for originIndex, originName := range originNames {
		if _, exists := seen[originName]; exists {
			errs = append(errs, fmt.Sprintf(
				"origin_sets[%d] contains origin %q more than once",
				index, originName,
			))
		}
		seen[originName] = struct{}{}

		origin, exists := topByName[originName]
		if !exists {
			errs = append(errs, fmt.Sprintf(
				"origin_sets[%d].origins[%d] references unknown origin %q",
				index, originIndex, originName,
			))
			continue
		}
		if !origin.Disabled.IsNull() && !origin.Disabled.IsUnknown() && origin.Disabled.ValueBool() {
			continue
		}
		enabled++
	}

	if enabled == 0 {
		errs = append(errs, fmt.Sprintf(
			"origin_sets[%d] (%q) must have at least one enabled origin",
			index, name,
		))
	}
	if set.FailoverOnProbeError.ValueBool() &&
		(set.Probe.IsNull() || set.Probe.IsUnknown() || set.Probe.ValueString() == "") {
		errs = append(errs, fmt.Sprintf(
			"origin_sets[%d] (%q) enables probe failover, but no probe is configured",
			index, name,
		))
	}
	if !set.Probe.IsNull() && !set.Probe.IsUnknown() && set.Probe.ValueString() != "" {
		if _, exists := probeNames[set.Probe.ValueString()]; !exists {
			errs = append(errs, fmt.Sprintf(
				"origin_sets[%d] (%q) references probe %q, which is not defined in origin_probes",
				index, name, set.Probe.ValueString(),
			))
		}
	}
	return errs
}

// ValidateOriginSetsModel validates all origin sets and top-level origin
// endpoint conflicts.
func ValidateOriginSetsModel(ctx context.Context, originSets []OriginSetModel, topOrigins []OriginModel, probeNames map[string]struct{}) []string {
	var errs []string
	for i, set := range originSets {
		errs = append(errs, ValidateOriginSetModel(ctx, set, i, topOrigins, probeNames)...)
	}
	return errs
}

func OriginSetAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"uuid":                       types.StringType,
		"name":                       types.StringType,
		"failover_response_codes":    types.ListType{ElemType: types.Int64Type},
		"failover_on_traffic_errors": types.BoolType,
		"failover_on_probe_error":    types.BoolType,
		"probe":                      types.StringType,
		"origins":                    types.ListType{ElemType: types.StringType},
	}
}

// defaultFailoverCodes is the backend default when none are specified.
var defaultFailoverCodes = []attr.Value{
	types.Int64Value(500),
	types.Int64Value(502),
	types.Int64Value(503),
	types.Int64Value(504),
}

func OriginSetAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"uuid": schema.StringAttribute{
			MarkdownDescription: "Origin set UUID (managed by system)",
			Computed:            true,
			// We Do NOT use UseStateForUnknown() here.
			// The OriginSetListPlanModifier resolves uuid from state
		},
		"name": schema.StringAttribute{
			MarkdownDescription: "Origin set name (referenced by domain mappings)",
			Required:            true,
		},
		"failover_response_codes": schema.ListAttribute{
			MarkdownDescription: "HTTP response codes from the primary origin that trigger failover to the secondary.\n" +
				"  - Defaults to [500, 502, 503, 504].",
			ElementType: types.Int64Type,
			Optional:    true,
			Computed:    true,
			Default: listdefault.StaticValue(
				types.ListValueMust(types.Int64Type, defaultFailoverCodes),
			),
		},
		"failover_on_traffic_errors": schema.BoolAttribute{
			MarkdownDescription: "Fail over when the primary origin reports traffic errors",
			Optional:            true,
			Computed:            true,
			Default:             booldefault.StaticBool(true),
		},
		"failover_on_probe_error": schema.BoolAttribute{
			MarkdownDescription: "Fail over when the configured health probe reports an error",
			Optional:            true,
			Computed:            true,
			Default:             booldefault.StaticBool(false),
		},
		"probe": schema.StringAttribute{
			MarkdownDescription: "Name of the origin probe used for probe-based failover",
			Optional:            true,
		},
		"origins": schema.ListAttribute{
			MarkdownDescription: "Exactly two origin names: index 0 = primary, index 1 = failover",
			Required:            true,
			ElementType:         types.StringType,
		},
	}
}

// OriginSetsToMap converts []OriginSetModel to the backend array format.
// It also returns a name→UUID map so that DomainsToMap can resolve
// target_mapping names to UUIDs in the same request.
func OriginSetsToMap(ctx context.Context, originSets []OriginSetModel, updateTransformCtx *ServiceTransformContext) ([]interface{}, map[string]string, error) {
	namesToUUIDs := make(map[string]string)
	result := make([]interface{}, 0, len(originSets))
	newDesiredOrder := make([]string, 0, len(originSets))

	for i := range originSets {
		os := &originSets[i]

		// Ensure UUID exists (generate if new)
		if os.Uuid.IsNull() || os.Uuid.IsUnknown() || os.Uuid.ValueString() == "" {
			os.Uuid = types.StringValue(GenerateUUID())
		}
		uuid := os.Uuid.ValueString()
		name := os.Name.ValueString()

		originNames := []string{}
		if !os.Origins.IsNull() && !os.Origins.IsUnknown() {
			if diags := os.Origins.ElementsAs(ctx, &originNames, false); diags.HasError() {
				return nil, nil, fmt.Errorf("origin_set %q: failed to read origin names", name)
			}
		}
		if len(originNames) != 2 {
			return nil, nil, fmt.Errorf("origin_set %q: failover requires exactly 2 origin names", name)
		}
		originIDs := make([]interface{}, 0, len(originNames))
		for _, originName := range originNames {
			originUUID, exists := updateTransformCtx.OriginNamesToUUIDs[originName]
			if !exists || originUUID == "" {
				return nil, nil, fmt.Errorf("origin_set %q: origin %q was not found in config.origins", name, originName)
			}
			originIDs = append(originIDs, originUUID)
		}

		// Collect failover_response_codes
		codes := []int64{}
		if !os.FailoverResponseCodes.IsNull() && !os.FailoverResponseCodes.IsUnknown() {
			if diags := os.FailoverResponseCodes.ElementsAs(ctx, &codes, false); diags.HasError() {
				return nil, nil, fmt.Errorf("origin_set %q: failed to read failover_response_codes", name)
			}
		}
		codesInterface := make([]interface{}, len(codes))
		for k, c := range codes {
			codesInterface[k] = c
		}

		osMap := map[string]interface{}{
			"uuid":       uuid,
			"name":       name,
			"type":       "failover",
			"origin_ids": originIDs,
			"failover_config": map[string]interface{}{
				"failover_response_codes": codesInterface,
			},
		}
		if !os.FailoverOnTrafficErrors.IsNull() && !os.FailoverOnTrafficErrors.IsUnknown() {
			osMap["failover_on_traffic_errors"] = os.FailoverOnTrafficErrors.ValueBool()
		} else {
			osMap["failover_on_traffic_errors"] = true
		}
		if !os.FailoverOnProbeError.IsNull() && !os.FailoverOnProbeError.IsUnknown() {
			osMap["failover_on_probe_error"] = os.FailoverOnProbeError.ValueBool()
		} else {
			osMap["failover_on_probe_error"] = false
		}
		if !os.Probe.IsNull() && !os.Probe.IsUnknown() && os.Probe.ValueString() != "" {
			if uuid, ok := updateTransformCtx.OriginProbeNamesToUUIDs[os.Probe.ValueString()]; ok {
				osMap["probe_id"] = uuid
			} else {
				return nil, nil, fmt.Errorf("origin_set %q: probe %q was not found in origin_probes", name, os.Probe.ValueString())
			}
		}
		result = append(result, osMap)
		namesToUUIDs[name] = uuid
		newDesiredOrder = append(newDesiredOrder, name)
	}

	updateTransformCtx.DesiredOriginSetOrder = newDesiredOrder
	return result, namesToUUIDs, nil
}

// OriginSetsFromMap converts the backend array to []OriginSetModel.
// It also returns a UUID→name map for use in DomainsFromMap.
func OriginSetsFromMap(ctx context.Context, raw []interface{}, updateTransformCtx *ServiceTransformContext) ([]OriginSetModel, map[string]string, error) {
	uuidToName := make(map[string]string)
	models := make([]OriginSetModel, 0, len(raw))
	desiredOrder := &updateTransformCtx.DesiredOriginSetOrder

	for _, item := range raw {
		osMap, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		var m OriginSetModel

		if uuid, ok := osMap["uuid"].(string); ok {
			m.Uuid = types.StringValue(uuid)
		}
		name, ok := osMap["name"].(string)
		if !ok || name == "" {
			// name is stored in the backend payload — missing means API contract violation
			return nil, nil, fmt.Errorf("origin_set missing required field 'name' in API response (uuid=%s)", m.Uuid.ValueString())
		}
		m.Name = types.StringValue(name)

		// Record UUID→name for domain mapping resolution
		if m.Uuid.ValueString() != "" && name != "" {
			uuidToName[m.Uuid.ValueString()] = name
		}

		// Deserialise failover_response_codes
		codes := defaultFailoverCodes
		if fc, ok := osMap["failover_config"].(map[string]interface{}); ok {
			if rawCodes, ok := fc["failover_response_codes"].([]interface{}); ok && len(rawCodes) > 0 {
				codes = make([]attr.Value, 0, len(rawCodes))
				for _, v := range rawCodes {
					switch n := v.(type) {
					case float64:
						codes = append(codes, types.Int64Value(int64(n)))
					case int64:
						codes = append(codes, types.Int64Value(n))
					}
				}
			}
		}
		m.FailoverResponseCodes = types.ListValueMust(types.Int64Type, codes)
		if value, ok := osMap["failover_on_traffic_errors"].(bool); ok {
			m.FailoverOnTrafficErrors = types.BoolValue(value)
		} else {
			m.FailoverOnTrafficErrors = types.BoolValue(true)
		}
		if value, ok := osMap["failover_on_probe_error"].(bool); ok {
			m.FailoverOnProbeError = types.BoolValue(value)
		} else {
			m.FailoverOnProbeError = types.BoolValue(false)
		}
		if probeID, ok := osMap["probe_id"].(string); ok {
			for name, uuid := range updateTransformCtx.OriginProbeNamesToUUIDs {
				if uuid == probeID {
					m.Probe = types.StringValue(name)
					break
				}
			}
			if m.Probe.IsNull() || m.Probe.IsUnknown() {
				m.Probe = types.StringValue(probeID)
			}
		} else {
			m.Probe = types.StringNull()
		}

		originNames := []string{}
		if originIDs, ok := osMap["origin_ids"].([]interface{}); ok {
			uuidToName := make(map[string]string)
			for originName, originUUID := range updateTransformCtx.OriginNamesToUUIDs {
				uuidToName[originUUID] = originName
			}
			for _, rawID := range originIDs {
				id, ok := rawID.(string)
				if !ok {
					continue
				}
				originName, found := uuidToName[id]
				if !found {
					return nil, nil, fmt.Errorf("origin_set %q: origin UUID %q was not found in config.origins", name, id)
				}
				originNames = append(originNames, originName)
			}
		} else if originsRaw, ok := osMap["origins"].([]interface{}); ok {
			// Legacy backend responses: preserve a stable positional name fallback
			// until state is refreshed. Top-level origins use their existing names
			// when they are present in the response.
			for i, rawOrigin := range originsRaw {
				oMap, ok := rawOrigin.(map[string]interface{})
				if !ok {
					continue
				}
				uuid, _ := oMap["uuid"].(string)
				originName := ""
				if uuid != "" {
					for name, originUUID := range updateTransformCtx.OriginNamesToUUIDs {
						if originUUID == uuid {
							originName = name
							break
						}
					}
				}
				if originName == "" {
					positionName := "secondary"
					if i == 0 {
						positionName = "primary"
					}
					originName = fmt.Sprintf("%s-%s", name, positionName)
				}
				originNames = append(originNames, originName)
			}
		}
		m.Origins = types.ListValueMust(types.StringType, func() []attr.Value {
			values := make([]attr.Value, 0, len(originNames))
			for _, originName := range originNames {
				values = append(values, types.StringValue(originName))
			}
			return values
		}())

		models = append(models, m)
	}

	reordered := alignItems(models, *desiredOrder)
	newDesiredOrder := make([]string, 0, len(reordered))
	for _, os := range reordered {
		newDesiredOrder = append(newDesiredOrder, os.Name.ValueString())
	}
	*desiredOrder = newDesiredOrder

	return reordered, uuidToName, nil
}
