package main

import (
	"slices"
	"testing"
)

func TestIOSBuildAsksForALargerMainThreadStack(t *testing.T) {
	const stack = "FLUTTER_XCODE_SOROQ_LDFLAGS_iphoneos_com_apple_product_type_application=-Wl,-stack_size,0x800000"
	cases := []struct {
		name      string
		env, want []string
	}{
		{"plain", []string{"A=1"},
			[]string{"A=1", "FLUTTER_XCODE_OTHER_LDFLAGS=$(inherited) $(SOROQ_LDFLAGS_$(PLATFORM_NAME)_$(PRODUCT_TYPE:c99extidentifier))", stack}},
		{"the user's flags are kept", []string{"FLUTTER_XCODE_OTHER_LDFLAGS=$(inherited) -lz", "A=1"},
			[]string{"A=1", "FLUTTER_XCODE_OTHER_LDFLAGS=$(inherited) -lz $(SOROQ_LDFLAGS_$(PLATFORM_NAME)_$(PRODUCT_TYPE:c99extidentifier))", stack}},
		{"the user's own size wins", []string{"FLUTTER_XCODE_OTHER_LDFLAGS=-Wl,-stack_size,0x400000"},
			[]string{"FLUTTER_XCODE_OTHER_LDFLAGS=-Wl,-stack_size,0x400000"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := withIOSMainStack(c.env); !slices.Equal(got, c.want) {
				t.Fatalf("got %q\nwant %q", got, c.want)
			}
		})
	}
}
