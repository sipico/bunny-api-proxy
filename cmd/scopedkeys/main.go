// Command scopedkeys manages the scoped bunny.net API keys of the test suite.
//
//	scopedkeys create -out new-keys.json   make a new set of keys (one e-mail per key)
//	scopedkeys check                       compare the real API with mockbunny for every key
//	scopedkeys clean                       delete what an interrupted check left behind
//	scopedkeys clean -unused-keys          the same for create: all keys that are not in the file
//	scopedkeys get -name all-RUCDS         print one key
//
// The keys are in a file that is encrypted with the account's API key, which
// is read from BUNNY_API_KEY. Only "get" prints a key; in a workflow, mask it.
//
// Exit codes: 0 done, 1 differences found, 2 it could not run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/scopedkeys"
)

// defaultFile is where the encrypted keys are in the repository.
const defaultFile = ".github/scoped-test-keys.json"

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "scopedkeys:", err) //nolint:errcheck // nothing to do if stderr fails
		return 2
	}
	if len(args) == 0 {
		return fail(errors.New("use: scopedkeys create|check|clean|get [flags]"))
	}
	fs := flag.NewFlagSet("scopedkeys "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("base-url", "https://api.bunny.net", "API base URL")
	file := fs.String("file", defaultFile, "the encrypted keys now in use")
	out := fs.String("out", "scoped-test-keys.json", "create: where to write the new encrypted keys")
	unused := fs.Bool("unused-keys", false, "clean: delete the test keys that are not in -file, instead of what a check left")
	name := fs.String("name", scopedkeys.FullKeyName, "get: which key")
	report := fs.String("report", "", "also write the report to this file")
	pause := fs.Duration("pause", 2*time.Second, "wait between polls and retries")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	account := getenv("BUNNY_API_KEY")
	if account == "" {
		return fail(errors.New("BUNNY_API_KEY is not set"))
	}
	client := &scopedkeys.Client{BaseURL: *baseURL, AccountKey: account, Pause: *pause}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	print := func(md string) error {
		if _, err := fmt.Fprintln(stdout, md); err != nil {
			return err
		}
		if *report == "" {
			return nil
		}
		return os.WriteFile(*report, []byte(md), 0o600) //nolint:gosec // path comes from the command line
	}

	switch args[0] {
	case "create":
		if *out == *file {
			return fail(errors.New("-out must not be the file in use: a failure would lose its keys"))
		}
		keep, err := currentBatch(account, *file)
		if err != nil {
			return fail(err)
		}
		// Before making keys: see that their file can be written.
		if err := os.WriteFile(*out, nil, 0o600); err != nil { //nolint:gosec // path comes from the command line
			return fail(err)
		}
		sealed, result, err := scopedkeys.Create(ctx, client, time.Now(), keep)
		if err != nil {
			return fail(err)
		}
		if err := errors.Join(os.WriteFile(*out, sealed, 0o600), print(result.Markdown())); err != nil { //nolint:gosec // path comes from the command line
			return fail(err)
		}
	case "check":
		header, set, err := scopedkeys.OpenFile(account, *file)
		if err != nil {
			return fail(err)
		}
		result, err := scopedkeys.Check(ctx, client, header, set, time.Now())
		if result != nil {
			err = errors.Join(err, print(result.Markdown()))
		}
		if err != nil {
			return fail(err)
		}
		if len(result.Findings) > 0 {
			return 1
		}
	case "clean":
		if !*unused {
			if err := scopedkeys.CleanCheck(ctx, client); err != nil {
				return fail(err)
			}
			return 0
		}
		keep, err := currentBatch(account, *file)
		if err != nil {
			return fail(err)
		}
		if err := scopedkeys.CleanCreate(ctx, client, keep); err != nil {
			return fail(err)
		}
	case "get":
		header, set, err := scopedkeys.OpenFile(account, *file)
		if err != nil {
			return fail(err)
		}
		if !time.Now().Before(header.Expires) {
			return fail(errors.New("the scoped test keys have expired"))
		}
		key, err := set.Get(*name)
		if err != nil {
			return fail(err)
		}
		if _, err := fmt.Fprintln(stdout, key); err != nil {
			return fail(err)
		}
	default:
		return fail(fmt.Errorf("unknown command %q", args[0]))
	}
	return 0
}

// currentBatch returns the batch of the file in use, "" when there is none.
// A file that the account key cannot open is not in use either: the key was
// replaced, maybe because it leaked, and the old one still opens the file.
func currentBatch(account, path string) (string, error) {
	h, _, err := scopedkeys.OpenFile(account, path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, scopedkeys.ErrCannotOpen) {
		return "", nil
	}
	return h.Batch, err
}
