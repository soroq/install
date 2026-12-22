package androidpatch

import (
	"strings"
	"testing"
)

// AND-07: an empty seed used to build an unsigned bundle without a word. Unsigned is now an explicit
// choice, checked before the plan is even read.
func TestBuildCodePatchBundleRefusesAnEmptySeedUnlessUnsignedIsAskedFor(t *testing.T) {
	missingPlan := t.TempDir() + "/no-such-plan.json"
	for name, tc := range map[string]struct {
		options CodePatchBuildOptions
		want    string
	}{
		"empty seed":            {CodePatchBuildOptions{CodePlanPath: missingPlan}, "signing seed is empty"},
		"whitespace seed":       {CodePatchBuildOptions{CodePlanPath: missingPlan, SeedBase64: " \n"}, "signing seed is empty"},
		"seed and unsigned":     {CodePatchBuildOptions{CodePlanPath: missingPlan, SeedBase64: "x", Unsigned: true}, "choose one"},
		"key id without a seed": {CodePatchBuildOptions{CodePlanPath: missingPlan, KeyID: "k", Unsigned: true}, "key id was given without"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := BuildCodePatchBundle(tc.options)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	// Asked for explicitly, the build proceeds to read the plan (and fails there, on the missing file).
	_, _, err := BuildCodePatchBundle(CodePatchBuildOptions{CodePlanPath: missingPlan, Unsigned: true})
	if err == nil || strings.Contains(err.Error(), "signing seed") {
		t.Fatalf("an explicit unsigned build must get past the seed check, got %v", err)
	}
}
