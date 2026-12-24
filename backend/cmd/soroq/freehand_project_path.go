package main

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// assertFreehandProjectPath refuses a patch run from another folder than the one its release was built in. The
// generated entrypoint has no package: URI, so the release's compiled code and records name it by its absolute
// path: from any other folder the patch would be compared against a library the release does not have.
func assertFreehandProjectPath(projectDir, interfaceSpec string) error {
	if interfaceSpec == "" {
		return nil // a v1 base records no such list
	}
	f, err := os.Open(interfaceSpec)
	if err != nil {
		return fmt.Errorf("read the release's interface record: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		_, uri, ok := strings.Cut(sc.Text(), "library: ")
		if !ok {
			continue
		}
		u, err := url.Parse(strings.Trim(strings.TrimSpace(uri), `'"`))
		if err != nil || u.Scheme != "file" || !strings.HasSuffix(u.Path, "/"+freehandBootstrapRelPath) {
			continue
		}
		built := filepath.FromSlash(strings.TrimSuffix(u.Path, "/"+freehandBootstrapRelPath))
		if samePath(built, projectDir) {
			return nil
		}
		return fmt.Errorf("this release was built in\n  %s\nand this patch is being built in\n  %s\n"+
			"A patch must be built in the folder its release was built in (the release's code records that path). "+
			"Put the project, with its .soroq folder, at the first path and run the command there", built, projectDir)
	}
	return sc.Err()
}

func samePath(a, b string) bool {
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}
