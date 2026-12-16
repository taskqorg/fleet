package contract

import "testing"

func TestDesignCaptureUploadNoteDoesNotHideAClassifiedFailure(t *testing.T) {
	for _, tc := range []struct{ stderr, detail string }{
		{"executor: diagnostic artifact upload failed\nexecutor: fixed Fleet design capture broker: broker_result (toolchain)", "toolchain"},
		{"executor: fixed Fleet design capture broker: broker_result (toolchain)", "toolchain"},
	} {
		got, ok := ParseDesignCaptureBrokerFailure(tc.stderr)
		if !ok || got.Detail != tc.detail || got.Diagnostic != "" {
			t.Fatalf("%q parsed as %+v, %v", tc.stderr, got, ok)
		}
	}
	problem := "script exited 1: designer exit 1\nboom\nexecutor: fixed Fleet design capture broker: broker_result (guest_failed)"
	if got := DesignCaptureDiagnosticFromProblem(problem); got != "designer exit 1\nboom" {
		t.Fatalf("diagnostic %q", got)
	}
}
