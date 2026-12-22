package main

import (
	"fleet/contract"
)

// proj: a test project as the executor decodes payload.project.
func proj(v any) contract.ProjectContext {
	p, err := projectContext(v)
	if err != nil {
		panic(err)
	}
	return p
}
