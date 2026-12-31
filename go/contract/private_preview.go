package contract

const (
	PrivatePreviewScript = "@fleet-private-preview/v1"
	PrivatePreviewMethod = "private-preview"
	PrivatePreviewInput  = "example/preview.json"
	// Three standalone documents at the existing 4 MiB per-scene limit,
	// encoded as base64, plus the JSON recipe.
	PrivatePreviewPackageBytes = 17 << 20
)
