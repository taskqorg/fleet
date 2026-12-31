package contract

// MeshyV2ReadConnection and MeshyV2ReadTool identify the existing balance grant
// used for Fleet's pre-cutover probe.
const MeshyV2ReadConnection = "meshy"
const MeshyV2ReadTool = "balance"

// MeshyV2ReadSuffix selects the pre-cutover read route on the existing grant.
// Old gateways reject the extra path segment before contacting the provider.
const MeshyV2ReadSuffix = "/meshy-v2-read"
