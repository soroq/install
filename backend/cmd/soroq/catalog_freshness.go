package main

// catalog_freshness.go is the client half of catalog anti-rollback (CAT-03).
//
// A catalog signature proves who signed a catalog, not that it is the current one: every catalog ever
// signed with the pinned key stays valid, so whoever can answer for the catalog route can serve an old
// one and re-select a frontend or toolchain that was withdrawn. The CLI therefore remembers the newest
// `generated_at` it has accepted, per API base and per route (v1 and v2 are separate documents with
// separate timelines), and refuses anything older.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// allowCatalogRollback is set by --allow-catalog-rollback. It accepts an older catalog once and lowers
// the remembered mark to it, which is what an operator rolling a catalog back deliberately needs.
var allowCatalogRollback bool

const catalogRollbackFlag = "allow-catalog-rollback"

// registerCatalogRollbackFlag adds the override to a command that resolves versions from a catalog.
func registerCatalogRollbackFlag(fs *flag.FlagSet) {
	fs.BoolVar(&allowCatalogRollback, catalogRollbackFlag, false,
		"operators only: accept a signed catalog older than the newest one this machine has seen (deliberate rollback)")
}

// catalogFreshnessState is ~/.soroq/catalog-freshness.json: "<api base> <route>" -> newest generated_at.
type catalogFreshnessState struct {
	SchemaVersion int               `json:"schema_version"`
	Newest        map[string]string `json:"newest_generated_at"`
}

// catalogFreshnessPath locates the record. A variable so tests that are not about freshness can keep
// one test's fixture catalog from being remembered against another's reused localhost port.
var catalogFreshnessPath = defaultCatalogFreshnessPath

func defaultCatalogFreshnessPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".soroq", "catalog-freshness.json"), nil
}

// enforceCatalogFreshness is called with the generated_at of a catalog whose signature has ALREADY been
// verified, so the timestamp compared and remembered is one the key holder wrote.
//
//   - nothing remembered for this base and route: accepted and remembered (first use, or a CLI
//     upgraded from a version that kept no record).
//   - newer than or equal to the remembered one: accepted; a newer one is remembered.
//   - older, or carrying no generated_at when a dated catalog was already accepted: refused, unless
//     --allow-catalog-rollback was passed.
//   - no generated_at and nothing remembered: accepted and nothing is remembered, so catalogs signed
//     before the field existed keep working.
func enforceCatalogFreshness(base, route, generatedAt string) error {
	statePath, err := catalogFreshnessPath()
	if err != nil {
		return fmt.Errorf("locate the catalog freshness record: %w", err)
	}
	state := catalogFreshnessState{SchemaVersion: 1, Newest: map[string]string{}}
	raw, err := os.ReadFile(statePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read the catalog freshness record %s: %w", statePath, err)
	default:
		if err := json.Unmarshal(raw, &state); err != nil {
			return fmt.Errorf("the catalog freshness record %s is unreadable (%v); it guards against a replayed catalog, "+
				"so it is not ignored. Delete the file to start a new record", statePath, err)
		}
		if state.Newest == nil {
			state.Newest = map[string]string{}
		}
	}

	key := strings.TrimRight(strings.TrimSpace(base), "/") + " " + route
	generatedAt = strings.TrimSpace(generatedAt)
	remembered := strings.TrimSpace(state.Newest[key])

	var served time.Time
	if generatedAt != "" {
		if served, err = time.Parse(time.RFC3339, generatedAt); err != nil {
			return fmt.Errorf("REFUSED: %s catalog generated_at %q is not an RFC 3339 time", route, generatedAt)
		}
	}
	if remembered == "" {
		if generatedAt == "" {
			return nil
		}
		return rememberCatalogGeneratedAt(statePath, state, key, generatedAt)
	}
	newest, err := time.Parse(time.RFC3339, remembered)
	if err != nil {
		return fmt.Errorf("the catalog freshness record %s holds an invalid time %q for %q; delete the file to start a new record",
			statePath, remembered, key)
	}
	if generatedAt != "" && !served.Before(newest) {
		if served.Equal(newest) {
			return nil
		}
		return rememberCatalogGeneratedAt(statePath, state, key, generatedAt)
	}
	servedLabel := "no generated_at"
	if generatedAt != "" {
		servedLabel = "generated_at " + generatedAt
	}
	if !allowCatalogRollback {
		return fmt.Errorf(
			"REFUSED: the %s catalog served by %s is older than one this machine already accepted.\n"+
				"  served:   %s\n"+
				"  accepted: generated_at %s (recorded in %s)\n"+
				"  Its signature is valid, but an older catalog can select a frontend or toolchain that was withdrawn, so\n"+
				"  it is treated as a replay. If the catalog was rolled back on purpose, the operator should publish it\n"+
				"  again with a fresh generated_at; to accept this one on this machine, re-run with --%s.",
			route, base, servedLabel, remembered, statePath, catalogRollbackFlag)
	}
	fmt.Fprintf(os.Stderr, "soroq: --%s: accepting the %s catalog (%s) although generated_at %s was accepted before\n",
		catalogRollbackFlag, route, servedLabel, remembered)
	if generatedAt == "" {
		delete(state.Newest, key)
		return writeCatalogFreshness(statePath, state)
	}
	return rememberCatalogGeneratedAt(statePath, state, key, generatedAt)
}

func rememberCatalogGeneratedAt(statePath string, state catalogFreshnessState, key, generatedAt string) error {
	state.Newest[key] = generatedAt
	return writeCatalogFreshness(statePath, state)
}

func writeCatalogFreshness(statePath string, state catalogFreshnessState) error {
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return fmt.Errorf("write the catalog freshness record: %w", err)
	}
	if err := writeFileAtomic(statePath, append(encoded, '\n')); err != nil {
		return fmt.Errorf("write the catalog freshness record %s: %w", statePath, err)
	}
	return nil
}
