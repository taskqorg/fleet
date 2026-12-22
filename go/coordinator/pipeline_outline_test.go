package main

import (
	"os"
	"testing"
)

// Requirement: every pipeline in the repository validates and has an outline line per step.
// Risk: a description field breaks loading, or a step disappears from the outline.
func TestPipelineOutlineRepository(t *testing.T) {
	files, _ := os.ReadDir("../../config/pipelines")
	for _, f := range files {
		b, err := os.ReadFile("../../config/pipelines/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		d, err := validatePipelineDef(b)
		if err != nil {
			t.Fatalf("%s: %v", f.Name(), err)
		}
		steps := 0
		for _, l := range pipelineOutline(d) {
			if l.N != nil {
				steps++
			}
		}
		if steps != len(d.Steps) {
			t.Fatalf("%s: %d outline steps for %d", f.Name(), steps, len(d.Steps))
		}
	}
}
