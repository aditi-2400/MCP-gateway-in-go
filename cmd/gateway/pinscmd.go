package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/pinning"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/router"
)

// shownFields are the pinned fields printed for review, in this order. The
// name is already in the heading.
var shownFields = []string{"title", "description", "inputSchema"}

const pinsUsage = `Usage:
  gateway pins list -db audit.db
  gateway pins approve -db audit.db -tool UPSTREAM__TOOL [-hash sha256:...]
  gateway pins approve -db audit.db -upstream UPSTREAM -all`

// runPins lists pinned tools or approves the ones waiting for review. It
// works on the gateway's audit database and can run next to a live gateway,
// which uses an approval from its next tools/list on.
func runPins(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, pinsUsage)
		return fmt.Errorf("%w: missing pins subcommand", errUsage)
	}
	switch args[0] {
	case "list":
		return runPinsList(ctx, args[1:], stdout, stderr)
	case "approve":
		return runPinsApprove(ctx, args[1:], stdin, stdout, stderr)
	default:
		fmt.Fprintln(stderr, pinsUsage)
		return fmt.Errorf("%w: unknown pins subcommand %q", errUsage, args[0])
	}
}

func runPinsList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("gateway pins list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(fs.Output(), pinsUsage); fs.PrintDefaults() }
	db := fs.String("db", "", "path to the gateway's audit database (required)")
	if err := parsePinsFlags(fs, args); err != nil {
		return err
	}
	if *db == "" {
		return usageFailure(fs, "missing -db")
	}

	store, err := openPins(ctx, *db)
	if err != nil {
		return err
	}
	defer store.Close()
	records, err := store.List(ctx)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintln(stdout, "No tools pinned yet. The gateway pins tools on its first tools/list.")
		return nil
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TOOL\tSTATUS\tSINCE\tHASH")
	for _, r := range records {
		status, since, hash := "approved", r.ApprovedAt, ""
		if r.Approved != nil {
			hash = r.Approved.Hash
		}
		if r.Pending != nil {
			status, since, hash = "waiting for review ("+changeKind(r)+")", r.PendingSince, r.Pending.Hash
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", printable(fullName(r)), status, since.UTC().Format(time.RFC3339), printable(hash))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

func runPinsApprove(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("gateway pins approve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(fs.Output(), pinsUsage); fs.PrintDefaults() }
	db := fs.String("db", "", "path to the gateway's audit database (required)")
	tool := fs.String("tool", "", "the tool to approve, as agents see it: upstream__tool")
	upstreamName := fs.String("upstream", "", "with -all: the upstream whose waiting tools to approve")
	all := fs.Bool("all", false, "approve every tool of -upstream that is waiting for review")
	hash := fs.String("hash", "", "approve this exact waiting version without asking (for scripts)")
	if err := parsePinsFlags(fs, args); err != nil {
		return err
	}
	switch {
	case *db == "":
		return usageFailure(fs, "missing -db")
	case *tool != "" && (*all || *upstreamName != ""):
		return usageFailure(fs, "use -tool, or -upstream with -all, not both")
	case *tool == "" && !*all:
		return usageFailure(fs, "missing -tool (or -upstream with -all)")
	case *all && *upstreamName == "":
		return usageFailure(fs, "-all needs -upstream")
	case *all && *hash != "":
		return usageFailure(fs, "-hash works with one -tool only")
	}

	var toolName string
	if *tool != "" {
		var found bool
		*upstreamName, toolName, found = strings.Cut(*tool, router.Separator)
		if !found || *upstreamName == "" || toolName == "" {
			return usageFailure(fs, fmt.Sprintf("-tool %q must look like upstream__tool", *tool))
		}
	}

	store, err := openPins(ctx, *db)
	if err != nil {
		return err
	}
	defer store.Close()
	_, records, err := store.Load(ctx, *upstreamName)
	if err != nil {
		return err
	}
	waiting := waitingRecords(records, toolName)
	if len(waiting) == 0 {
		what := *tool
		if what == "" {
			what = "upstream " + *upstreamName
		}
		return fmt.Errorf("%s has nothing waiting for review", what)
	}

	if *hash != "" {
		if err := store.Approve(ctx, *upstreamName, toolName, *hash, time.Now()); err != nil {
			if errors.Is(err, pinning.ErrNothingPending) {
				return fmt.Errorf("%s has no waiting version with hash %s; see `gateway pins list`", *tool, *hash)
			}
			return err
		}
		printApproved(stdout, waiting[0].Upstream, waiting[0].Tool, *hash)
		return nil
	}

	for _, r := range waiting {
		showForReview(stdout, r)
	}
	question := "Approve the waiting version?"
	if *all {
		question = fmt.Sprintf("Approve these %d tools?", len(waiting))
	}
	yes, err := confirm(stdin, stdout, question)
	if err != nil {
		return err
	}
	if !yes {
		fmt.Fprintln(stdout, "Nothing approved.")
		return nil
	}

	// Each approval names the hash that was shown, so a version that
	// arrived while the person was reading is never approved.
	var errs []error
	for _, r := range waiting {
		err := store.Approve(ctx, r.Upstream, r.Tool, r.Pending.Hash, time.Now())
		switch {
		case errors.Is(err, pinning.ErrNothingPending):
			errs = append(errs, fmt.Errorf("%s changed again while you were reviewing; it was not approved. Run the command again to see the new version", printable(fullName(r))))
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", printable(fullName(r)), err))
		default:
			printApproved(stdout, r.Upstream, r.Tool, r.Pending.Hash)
		}
	}
	return errors.Join(errs...)
}

func parsePinsFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if fs.NArg() > 0 {
		return usageFailure(fs, "unexpected arguments")
	}
	return nil
}

// openPins opens the pin tables of an existing database. A missing file is
// an error, so a typo in -db doesn't create an empty database.
func openPins(ctx context.Context, path string) (*pinning.SQLiteStore, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("pins: %w", err)
	}
	return pinning.OpenSQLite(ctx, path)
}

// waitingRecords returns the records with a version waiting for review:
// only tool if it is set, otherwise all of them, sorted by name.
func waitingRecords(records map[string]pinning.ToolRecord, tool string) []pinning.ToolRecord {
	var waiting []pinning.ToolRecord
	for name, r := range records {
		if r.Pending != nil && (tool == "" || name == tool) {
			waiting = append(waiting, r)
		}
	}
	slices.SortFunc(waiting, func(a, b pinning.ToolRecord) int { return cmp.Compare(a.Tool, b.Tool) })
	return waiting
}

func fullName(r pinning.ToolRecord) string {
	return r.Upstream + router.Separator + r.Tool
}

func changeKind(r pinning.ToolRecord) string {
	if r.Approved == nil {
		return "new"
	}
	return "changed"
}

// showForReview prints a waiting tool, and its approved version if it has
// one. Every piece of tool text is escaped, since it comes from the upstream.
func showForReview(w io.Writer, r pinning.ToolRecord) {
	if r.Approved == nil {
		fmt.Fprintf(w, "%s: new, never approved\n", printable(fullName(r)))
	} else {
		fmt.Fprintf(w, "%s: changed since it was approved\n", printable(fullName(r)))
		fmt.Fprintf(w, "  approved %s  %s\n", r.ApprovedAt.UTC().Format(time.RFC3339), printable(r.Approved.Hash))
		showDefinition(w, r.Approved.Definition)
	}
	fmt.Fprintf(w, "  waiting since %s  %s\n", r.PendingSince.UTC().Format(time.RFC3339), printable(r.Pending.Hash))
	showDefinition(w, r.Pending.Definition)
	fmt.Fprintln(w)
}

func showDefinition(w io.Writer, definition json.RawMessage) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(definition, &fields); err != nil {
		fmt.Fprintf(w, "    (unreadable definition: %v)\n", err)
		return
	}
	for _, key := range shownFields {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		text := string(raw)
		var s string
		if json.Unmarshal(raw, &s) == nil {
			text = s
		}
		fmt.Fprintf(w, "    %s: %s\n", key, printable(text))
	}
}

// confirm asks a yes/no question. Only "y" or "yes" (any case) counts as
// yes; anything else, including no input at all, is no.
func confirm(stdin io.Reader, stdout io.Writer, question string) (bool, error) {
	fmt.Fprintf(stdout, "%s [y/N] ", question)
	answer, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read answer: %w", err)
	}
	fmt.Fprintln(stdout)
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

func printApproved(w io.Writer, upstream, tool, hash string) {
	fmt.Fprintf(w, "Approved %s (%s). The gateway uses it from its next tools/list.\n",
		printable(upstream+router.Separator+tool), printable(hash))
}
