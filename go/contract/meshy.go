package contract

import (
	"encoding/json"
	"strings"
)

// MeshyV2ReadConnection and MeshyV2ReadTool identify the existing balance grant
// used for Fleet's pre-cutover probe.
const MeshyV2ReadConnection = "meshy"
const MeshyV2ReadTool = "balance"

// MeshyV2ReadSuffix selects the pre-cutover read route on the existing grant.
// Old gateways reject the extra path segment before contacting the provider.
const MeshyV2ReadSuffix = "/meshy-v2-read"

// MeshyV2GatewayField is reserved for snapshot paths that require the v2
// adapter. An older gateway rejects the path argument before calling Meshy.
const MeshyV2GatewayField = "meshy_v2_gateway"
const MeshyV2GatewayPrefix = "/{" + MeshyV2GatewayField + "}"

// MeshyV2SubmitInput applies the same migration defaults for a gateway write and
// for verifying the input echoed by Meshy after a lost submit response.
func MeshyV2SubmitInput(path string, args map[string]json.RawMessage) string {
	kind := strings.TrimPrefix(path, "/openapi/v2/")
	if kind == path {
		return ""
	}
	defaultTo := func(key, value string) {
		if _, supplied := args[key]; !supplied {
			args[key] = json.RawMessage(value)
		}
	}
	switch kind {
	case "image-to-3d", "multi-image-to-3d":
		delete(args, "alpha_thumbnail") // v2 thumbnail_url already has a transparent background.
		if kind == "image-to-3d" {
			switch string(args["model_type"]) {
			case `"smart-topology"`:
				defaultTo("ai_model", `"meshy-smart-topology-latest"`)
				delete(args, "model_type")
			case `"standard"`:
				delete(args, "model_type")
			}
			delete(args, "surface_mode")
		}
		delete(args, "symmetry_mode")
		for old, replacement := range map[string][2]string{
			"hd_texture":  {"texture_resolution", `"4k"`},
			"ultra_mode":  {"geometry_resolution", `"2k"`},
			"is_a_t_pose": {"pose_mode", `"t-pose"`},
		} {
			switch string(args[old]) {
			case "true":
				defaultTo(replacement[0], replacement[1])
				delete(args, old)
			case "false":
				delete(args, old)
			}
		}
		if _, prompt := args["texture_prompt"]; prompt {
			delete(args, "texture_image_url")
		}
		defaultTo("ai_model", `"meshy-7.5"`)
		defaultTo("target_formats", `["glb","obj","fbx","stl","usdz"]`)
		if string(args["should_texture"]) != "false" {
			if string(args["texture_model"]) == `"meshy-6"` {
				args["texture_model"] = json.RawMessage(`"meshy-7"`)
			}
			model := `"meshy-7"`
			if kind == "image-to-3d" && string(args["ai_model"]) == `"meshy-6-lite"` {
				model = `"meshy-6-lite"`
			}
			defaultTo("texture_model", model)
		}
	case "image-to-image":
		background := `"opaque"`
		if string(args["generate_multi_view"]) == "true" || string(args["remove_background"]) == "true" {
			background = `"transparent"`
		}
		if raw := string(args["remove_background"]); raw == "true" || raw == "false" {
			delete(args, "remove_background")
		}
		defaultTo("background", background)
	case "rigging":
		if string(args["animation_type"]) != `"quadruped"` {
			defaultTo("height_meters", "1.7")
			defaultTo("skeleton_template", `"meshyrig"`)
		}
		kind = "rig"
	default:
		return ""
	}
	delete(args, "api_key")
	return kind
}
