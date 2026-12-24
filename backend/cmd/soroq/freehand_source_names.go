package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SOURCE NAMES FOR AN OBFUSCATED BASE.
//
// gen_snapshot --obfuscate writes the names of the SHIPPED binary into every file it records about the
// build: the dependency map, code fingerprints, field layout, call graph and object graph. The patch side
// asks those files about source names. Unmatched, a question like "was this changed function copied into
// other code?" is answered "no", and the patch ships without reaching that code.
//
// So the release translates the names back once, before anything is saved with the base. The obfuscator
// renames globally and one to one, and its map is saved with the base, so the translation is exact.
type freehandSourceNames map[string]string // shipped name -> source name

func loadFreehandSourceNames(mapPath string) (freehandSourceNames, error) {
	raw, err := os.ReadFile(mapPath)
	if err != nil {
		return nil, err
	}
	var flat []string // source, shipped, source, shipped, ...
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, fmt.Errorf("read the obfuscation map %s: %w", mapPath, err)
	}
	if len(flat)%2 != 0 {
		return nil, fmt.Errorf("the obfuscation map %s has an odd number of entries", mapPath)
	}
	names := make(freehandSourceNames, len(flat)/2)
	for i := 0; i < len(flat); i += 2 {
		if prev, ok := names[flat[i+1]]; ok && prev != flat[i] {
			return nil, fmt.Errorf("the obfuscation map %s gives %q to both %q and %q", mapPath, flat[i+1], prev, flat[i])
		}
		names[flat[i+1]] = flat[i]
	}
	return names, nil
}

// vmNameParts: VM prefixes, the name, a private library key or closure id, and the `=` of a setter.
var vmNameParts = regexp.MustCompile(`(?s)^((?:get:|set:|init:|dyn:|new |\[[a-z-]+\] )*)(.*?)((?:@\d+|@<\d+>)?)(=?)$`)

// name translates one library, class or member name. A name the map does not hold was never renamed.
func (n freehandSourceNames) name(s string) string {
	if src, ok := n[s]; ok {
		return src
	}
	p := vmNameParts.FindStringSubmatch(s)
	if p == nil {
		return s
	}
	prefix, bare, key, eq := p[1], p[2], p[3], p[4]
	if src, ok := n[bare+key+eq]; ok {
		return prefix + src
	}
	if src, ok := n[bare+eq]; ok {
		return prefix + strings.TrimSuffix(src, eq) + key + eq
	}
	if src, ok := n[bare+key]; ok {
		return prefix + src + eq
	}
	if src, ok := n[bare]; ok {
		return prefix + src + key + eq
	}
	// `Class.constructor`; a library URI is one name.
	if strings.Contains(bare, ".") && !strings.Contains(bare, ":") {
		parts := strings.Split(bare+key, ".")
		for i, part := range parts {
			if part != "" {
				parts[i] = n.name(part)
			}
		}
		return prefix + strings.Join(parts, ".") + eq
	}
	return s
}

// identity translates `library::Class::member` or `library|Class|member`; anything else is returned as is.
func (n freehandSourceNames) identity(s string) string {
	sep := "::"
	if !strings.Contains(s, sep) {
		if sep = "|"; !strings.Contains(s, sep) {
			return s
		}
	}
	parts := strings.SplitN(s, sep, 3)
	for i, part := range parts {
		if part != "" {
			parts[i] = n.name(part)
		}
	}
	return strings.Join(parts, sep)
}

// table translates the identities of a tab-separated table gen_snapshot wrote. Comments (but the call graph's `knows`
// records) and the field layout's constant rows (encoded values) name nothing.
func (n freehandSourceNames) table(raw []byte) []byte {
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "#") && !strings.HasPrefix(line, callGraphKnowsPrefix) || strings.HasPrefix(line, "@const\t") {
			continue
		}
		cols := strings.Split(line, "\t")
		for c := range cols {
			cols[c] = n.identity(cols[c])
		}
		lines[i] = strings.Join(cols, "\t")
	}
	return []byte(strings.Join(lines, "\n"))
}

// translateFreehandBuildRecords rewrites, in place, the files this build's gen_snapshot wrote, before
// anything reads them. An empty path is a record the engine does not write; the dependency map is absent
// when nothing was inlined.
func translateFreehandBuildRecords(mapPath, graphPath string, tables ...string) error {
	names, err := loadFreehandSourceNames(mapPath)
	if err != nil {
		return err
	}
	for _, p := range tables {
		if p == "" {
			continue
		}
		raw, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue // the record's own collector decides whether it may be missing
		}
		if err != nil {
			return err
		}
		if err := writeFileSync(p, names.table(raw), 0o600); err != nil {
			return err
		}
	}
	if err := names.objectGraph(graphPath); err != nil {
		return fmt.Errorf("translate the object graph %s: %w", graphPath, err)
	}
	return nil
}

const (
	frontendObfuscatedManifestMarker = "bin/cache/soroq/obfuscated_manifest_v1.json"
	frontendObfuscatedManifestSchema = "soroq.frontend_capability.obfuscated_manifest.v1"
)

// requireFrontendObfuscatedManifest refuses an obfuscated release on a frontend that hands gen_snapshot the
// list of patchable functions in source names only: every function --obfuscate renamed would miss the list,
// and a patch of it would install and change nothing.
func requireFrontendObfuscatedManifest(flutterRoot string) error {
	raw, err := os.ReadFile(filepath.Join(flutterRoot, filepath.FromSlash(frontendObfuscatedManifestMarker)))
	var doc struct {
		Schema string `json:"schema"`
	}
	if err == nil && json.Unmarshal(raw, &doc) == nil && doc.Schema == frontendObfuscatedManifestSchema {
		return nil
	}
	return errors.New("this Soroq Flutter frontend cannot make renamed functions patchable, so an iOS release built with " +
		"--obfuscate could not be patched reliably. Update the frontend with `soroq setup --platforms=ios`, or release " +
		"without --obfuscate")
}

// requireObfuscatedBaseSourceNames refuses to patch an obfuscated base released before the fix above.
func requireObfuscatedBaseSourceNames(base *FreehandBaselineMeta) error {
	if !base.Obfuscation.isEnabled() || base.ObfuscatedNamesResolved {
		return nil
	}
	return errors.New("this obfuscated release was made by an older Soroq version that left the functions --obfuscate " +
		"renamed unpatchable, so a patch could install and change nothing. Make a new store release with this version, " +
		"then patch that one")
}

// namedNodeTypes are the object graph's nodes whose name is a declaration's. A string object's name is its
// value, which the app sees unchanged, so strings stay as they are.
var namedNodeTypes = map[string]bool{"Function": true, "Class": true, "Library": true, "Field": true, "Script": true}

// objectGraph translates the declaration names of a V8 heap snapshot in place.
func (n freehandSourceNames) objectGraph(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	var head struct {
		Meta struct {
			NodeFields []string          `json:"node_fields"`
			NodeTypes  []json.RawMessage `json:"node_types"`
		} `json:"meta"`
	}
	var nodes []int64
	var strs, types []string
	if err := json.Unmarshal(doc["snapshot"], &head); err != nil {
		return err
	}
	if len(head.Meta.NodeTypes) == 0 {
		return fmt.Errorf("the object graph names no node types")
	}
	for _, part := range []struct {
		raw json.RawMessage
		to  any
	}{{head.Meta.NodeTypes[0], &types}, {doc["nodes"], &nodes}, {doc["strings"], &strs}} {
		if err := json.Unmarshal(part.raw, part.to); err != nil {
			return err
		}
	}
	size := len(head.Meta.NodeFields)
	if size < 2 || head.Meta.NodeFields[0] != "type" || head.Meta.NodeFields[1] != "name" || len(nodes)%size != 0 {
		return fmt.Errorf("the object graph has an unknown node layout %q", head.Meta.NodeFields)
	}
	moved := map[int64]int64{} // string index -> index of its translation
	for i := 0; i < len(nodes); i += size {
		t, s := nodes[i], nodes[i+1]
		if t < 0 || t >= int64(len(types)) || s < 0 || s >= int64(len(strs)) {
			return fmt.Errorf("the object graph's node %d is out of range", i/size)
		}
		if !namedNodeTypes[types[t]] {
			continue
		}
		to, ok := moved[s]
		if !ok {
			to = s
			if src := n.name(strs[s]); src != strs[s] {
				to = int64(len(strs))
				strs = append(strs, src)
			}
			moved[s] = to
		}
		nodes[i+1] = to
	}
	for key, v := range map[string]any{"nodes": nodes, "strings": strs} {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return err
		}
		doc[key] = b.Bytes()
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return writeFileSync(path, out, 0o600)
}
