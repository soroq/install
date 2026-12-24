package main

import "strings"

// An iPhone gives an app's main thread 1 MB of stack, and Flutter runs the app's Dart code on that thread. A patch
// runs interpreted: a call from compiled into patched code and back takes about 2 KB of it, against some hundred
// bytes for a compiled call. Building or laying out a widget tree is one deep recursion, so a large patch met
// "Stack Overflow" on a tree 50 widgets of nested containers deep, where the store build had room for hundreds
// (2026-12-23; a Mac hides it with its 8 MB). The linker records the size an executable wants for its main thread
// (LC_MAIN), and the kernel honours it: store builds ask for 8 MB. Only address space is reserved; pages are used as
// the stack grows.
const (
	iosMainStackSize = "0x800000"

	xcodeSettingPrefix = "FLUTTER_XCODE_" // Flutter hands FLUTTER_XCODE_<NAME>=<value> to xcodebuild as <NAME>=<value>
	iosLDFlagsEnv      = xcodeSettingPrefix + "OTHER_LDFLAGS"
	// Named by the target's platform and product type, so that only the iPhone app itself gets the flag. The same
	// settings reach every target: the linker refuses the flag for frameworks (every pod), and an app extension or a
	// watch app, executables too, run no patched code.
	iosStackFlagEnv = xcodeSettingPrefix + "SOROQ_LDFLAGS_iphoneos_com_apple_product_type_application"
	iosStackFlagRef = "$(SOROQ_LDFLAGS_$(PLATFORM_NAME)_$(PRODUCT_TYPE:c99extidentifier))"
)

// withIOSMainStack adds the main thread's stack size to a `flutter build ios` environment, keeping linker flags the
// user passes the same way.
func withIOSMainStack(env []string) []string {
	flags := "$(inherited)"
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, iosLDFlagsEnv+"="); ok {
			flags = value
			continue
		}
		if strings.HasPrefix(kv, iosStackFlagEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	if strings.Contains(flags, "-stack_size") {
		return append(out, iosLDFlagsEnv+"="+flags) // the user's own size
	}
	return append(out,
		iosLDFlagsEnv+"="+strings.TrimSpace(flags+" "+iosStackFlagRef),
		iosStackFlagEnv+"=-Wl,-stack_size,"+iosMainStackSize)
}
