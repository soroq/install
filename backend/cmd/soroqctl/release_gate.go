package main

// soroqctl release-gate verify --receipt <file> [--receipts <dir> --pair <frontend-id>@<sha256>,<toolchain-id>@<sha256> ...]
//
// Re-validates a receipt written by scripts/release_gate.sh with the SAME code the catalog publishers use
// (internal/releasegate), so a receipt the script calls passing is one `soroq catalog publish-v2` will
// accept. release_gate.sh runs it on every passing receipt. With --pair, it answers what a publish would:
// is each pair covered by a passing receipt in --receipts?

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"soroq/backend/internal/releasegate"
)

func runReleaseGate(args []string, w io.Writer) error {
	if len(args) == 0 || args[0] != "verify" {
		return errors.New("usage: soroqctl release-gate verify --receipt FILE | --pair FE@SHA,TC@SHA [--receipts DIR]")
	}
	fs := flag.NewFlagSet("release-gate verify", flag.ContinueOnError)
	receipt := fs.String("receipt", "", "a receipt file to validate")
	receipts := fs.String("receipts", "", "receipts directory for --pair (default: $"+releasegate.EnvReceiptsDir+" or "+releasegate.DefaultReceiptsDir+" found from the current directory)")
	var pairs pairFlag
	fs.Var(&pairs, "pair", "repeatable: <frontend-id>@<sha256>,<toolchain-id>@<sha256> that must be covered by a passing receipt")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if (*receipt == "") == (len(pairs) == 0) {
		return errors.New("give exactly one of --receipt or --pair")
	}
	if *receipt != "" {
		r, err := releasegate.Load(*receipt)
		if err != nil {
			return fmt.Errorf("REFUSED: %s is not a passing release-gate receipt: %w", *receipt, err)
		}
		fmt.Fprintf(w, "receipt %s: PASSING for candidate %s (%s): frontend %s, %d toolchain(s)\n", *receipt, r.CandidateID, r.Timestamp, r.Frontend.ID, len(r.Toolchains))
		printWaivers(w, r)
		return nil
	}
	dir, err := releasegate.ResolveDir(*receipts)
	if err != nil {
		return err
	}
	matches, err := releasegate.Require(dir, pairs)
	if err != nil {
		return err
	}
	for _, m := range matches {
		fmt.Fprintf(w, "%s: covered by %s (candidate %s, %s)\n", m.Pair.Where, m.Path, m.Receipt.CandidateID, m.Receipt.Timestamp)
		printWaivers(w, m.Receipt)
	}
	return nil
}

func printWaivers(w io.Writer, r releasegate.Receipt) {
	for _, wv := range r.Waivers {
		fmt.Fprintf(w, "  WAIVED gate %s: %s\n", wv.Gate, wv.Reason)
	}
}

type pairFlag []releasegate.Pair

func (p *pairFlag) String() string { return fmt.Sprint(len(*p)) }

func (p *pairFlag) Set(v string) error {
	fe, tc, ok := strings.Cut(v, ",")
	feID, feSHA, ok1 := strings.Cut(fe, "@")
	tcID, tcSHA, ok2 := strings.Cut(tc, "@")
	if !ok || !ok1 || !ok2 || feID == "" || tcID == "" || !sha256HexPattern.MatchString(feSHA) || !sha256HexPattern.MatchString(tcSHA) {
		return fmt.Errorf("want <frontend-id>@<sha256>,<toolchain-id>@<sha256>, got %q", v)
	}
	*p = append(*p, releasegate.Pair{Where: "pair " + fmt.Sprint(len(*p)+1), FrontendID: feID, FrontendSHA256: feSHA, ToolchainID: tcID, ToolchainSHA256: tcSHA})
	return nil
}
