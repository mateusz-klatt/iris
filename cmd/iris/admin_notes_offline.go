package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/mateusz-klatt/iris/internal/store"
)

var (
	stoppedNotesReviewPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reconcileStoppedNotes     = store.ReconcileStoppedNotes
	reopenStoppedNotes        = store.ReopenStoppedNotes
)

func stoppedNotesReviewFlag(flags *flag.FlagSet) *string {
	reviewed := new(string)
	flags.Func("reviewed", "digest from the preview", func(value string) error {
		if !stoppedNotesReviewPattern.MatchString(value) || *reviewed != "" {
			return errors.New("expected one review digest of 64 lowercase hexadecimal characters")
		}
		*reviewed = value
		return nil
	})
	return reviewed
}

func reconcileStoppedNotesCommand(ctx context.Context, filename string, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("admin notes reconcile", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var limits store.NoteLimits
	noFinal := flags.Bool("no-final", false, "proceed without a verified final snapshot")
	flags.IntVar(&limits.Days, "days", 0, "verified note age limit in days")
	flags.IntVar(&limits.Versions, "versions", 0, "verified recent version limit")
	apply := flags.Bool("apply", false, "apply the reviewed plan")
	reviewed := stoppedNotesReviewFlag(flags)
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || filename == "" || strings.HasPrefix(filename, "-") ||
		!*noFinal || limits.Days < 1 || limits.Days > 30 || limits.Versions < 1 || limits.Versions > 100 || *apply != (*reviewed != "") {
		return errors.New(adminUsage)
	}
	review, err := reconcileStoppedNotes(ctx, filename, limits, *reviewed)
	if err != nil {
		return err
	}
	return printStoppedNoteReview(stdout, review)
}

func reopenStoppedNotesCommand(ctx context.Context, filename string, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("admin notes reopen", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var scope store.StoppedNoteScope
	selectors := 0
	flags.BoolFunc("all", "reopen eligible empty scopes", func(value string) error {
		var err error
		scope.All, err = strconv.ParseBool(value)
		selectors++
		return err
	})
	flags.Func("repository", "immutable repository ID", func(value string) error {
		scope.RepositoryID = value
		selectors++
		return nil
	})
	flags.Func("account", "immutable account ID", func(value string) error {
		scope.AccountID = value
		selectors++
		return nil
	})
	flags.BoolVar(&scope.Discard, "discard", false, "discard the selected scope's notes")
	accessReviewed := flags.Bool("access-reviewed", false, "confirm the scope's current rights were reviewed")
	reviewed := stoppedNotesReviewFlag(flags)
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || filename == "" || strings.HasPrefix(filename, "-") ||
		selectors != 1 || (!scope.All && !usableTokenText(scope.RepositoryID) && !usableTokenText(scope.AccountID)) ||
		(scope.All && scope.Discard) || *accessReviewed != (*reviewed != "") {
		return errors.New(adminUsage)
	}
	review, err := reopenStoppedNotes(ctx, filename, scope, *reviewed)
	if err != nil {
		return err
	}
	return printStoppedNoteReview(stdout, review)
}

func printStoppedNoteReview(stdout io.Writer, review store.StoppedNoteReview) error {
	var out strings.Builder
	fmt.Fprintf(&out, "stream: %s\n", terminal(review.Stream))
	if review.PriorLimits != nil {
		fmt.Fprintf(&out, "days before: %d\nversions before: %d\ndays after: %d\nversions after: %d\n",
			review.PriorLimits.Days, review.PriorLimits.Versions, review.Days, review.Versions)
	} else {
		fmt.Fprintf(&out, "days: %d\nversions: %d\n", review.Days, review.Versions)
	}
	fmt.Fprintf(&out, "recovery pending: %d\napplied: %d\n", noteStatusFlag(review.RecoveryPending), noteStatusFlag(review.Applied))
	for _, scope := range review.Scopes {
		fmt.Fprintf(&out, "scope: %s %s %s (%d notes)\n", terminal(scope.Kind), terminal(scope.ID), terminal(scope.Decision), scope.Notes)
	}
	for _, right := range review.Rights {
		fmt.Fprintf(&out, "right: %s %s %s", terminal(right.Kind), terminal(right.ID), terminal(right.Access))
		if right.Name != "" {
			fmt.Fprintf(&out, " name=%s", strconv.QuoteToASCII(right.Name))
		}
		out.WriteByte('\n')
	}
	if !review.Applied {
		fmt.Fprintf(&out, "reviewed: %s\n", terminal(review.Reviewed))
	}
	_, err := io.WriteString(stdout, out.String())
	return err
}
