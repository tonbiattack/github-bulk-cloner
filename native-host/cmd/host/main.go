// Command github-bulk-cloner-host is the Chrome Native Messaging host.
//
// It reads length-prefixed JSON requests on stdin and writes length-prefixed
// JSON responses on stdout. All diagnostics go to stderr, because stdout is
// reserved for the protocol.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/tonbiattack/github-bulk-cloner/native-host/internal/clone"
	"github.com/tonbiattack/github-bulk-cloner/native-host/internal/protocol"
	"github.com/tonbiattack/github-bulk-cloner/native-host/internal/validate"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

// maxRepositories bounds a single request so one click cannot start an
// unbounded amount of work.
const maxRepositories = 200

func main() {
	// Chrome launches the host with the caller's origin as an argument. It is
	// informational only; the registry entry already restricts callers.
	_ = flag.String("parent-window", "", "parent window handle supplied by Chrome")
	showVersion := flag.Bool("version", false, "print the host version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Fprintln(os.Stderr, version)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serve(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintf(os.Stderr, "host: %v\n", err)
		os.Exit(1)
	}
}

// serve runs the request loop until stdin closes.
func serve(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	reader := protocol.NewReader(stdin)
	writer := protocol.NewWriter(stdout)

	for {
		req, err := reader.ReadRequest()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			// A malformed frame is unrecoverable: the stream is out of sync.
			return err
		}

		switch req.Type {
		case protocol.TypePing:
			// Report what the host can do so the popup can diagnose setup
			// problems instead of guessing. Probing does not need the root.
			probe := &clone.Runner{Log: stderr}
			pong := protocol.Pong{
				Type:         protocol.TypePong,
				Version:      version,
				Capabilities: probe.Capabilities(ctx),
			}
			if err := writer.Write(pong); err != nil {
				return err
			}
		case protocol.TypeClone:
			handleClone(ctx, writer, stderr, req)
		case protocol.TypePull:
			handlePull(ctx, writer, stderr, req)
		default:
			_ = writer.Write(protocol.Error{
				Type:      protocol.TypeError,
				RequestID: req.RequestID,
				Code:      "unsupported_type",
				Message:   fmt.Sprintf("未対応のメッセージ種別です: %q", req.Type),
			})
		}
	}
}

// handleClone validates the request, clones each repository in order, and
// reports a per-repository result followed by a summary.
func handleClone(ctx context.Context, writer *protocol.Writer, stderr io.Writer, req protocol.Request) {
	handleRepositories(ctx, writer, stderr, req, func(r *clone.Runner, spec string) protocol.Result {
		return r.Clone(ctx, req.RequestID, spec)
	})
}

// handlePull fast-forwards repositories that are already cloned. It never
// creates anything, so a repository that is not on disk is reported as a
// failure rather than cloned implicitly.
func handlePull(ctx context.Context, writer *protocol.Writer, stderr io.Writer, req protocol.Request) {
	handleRepositories(ctx, writer, stderr, req, func(r *clone.Runner, spec string) protocol.Result {
		return r.Pull(ctx, req.RequestID, spec)
	})
}

// handleRepositories validates the request envelope shared by every
// per-repository operation, then runs op for each distinct repository and
// reports one result each, followed by a summary.
func handleRepositories(
	ctx context.Context,
	writer *protocol.Writer,
	stderr io.Writer,
	req protocol.Request,
	op func(*clone.Runner, string) protocol.Result,
) {
	fail := func(code, message string) {
		_ = writer.Write(protocol.Error{
			Type:      protocol.TypeError,
			RequestID: req.RequestID,
			Code:      code,
			Message:   message,
		})
	}

	if req.RequestID == "" {
		fail("invalid_request", "requestId がありません")
		return
	}
	if len(req.Repositories) == 0 {
		fail("invalid_request", "リポジトリが選択されていません")
		return
	}
	if len(req.Repositories) > maxRepositories {
		fail("too_many_repositories", fmt.Sprintf("一度に指定できるのは %d 件までです", maxRepositories))
		return
	}

	root, err := validate.Root(req.Root)
	if err != nil {
		fail("invalid_root", err.Error())
		return
	}

	layout := req.Layout
	if layout == "" {
		layout = protocol.LayoutFlat
	}
	if layout != protocol.LayoutFlat && layout != protocol.LayoutOwner {
		fail("invalid_layout", fmt.Sprintf("保存先レイアウトが不正です: %q", req.Layout))
		return
	}

	runner := &clone.Runner{Root: root, Layout: layout, Log: stderr}
	if err := runner.CheckTools(); err != nil {
		fail("git_missing", err.Error())
		return
	}

	var summary protocol.Summary
	seen := make(map[string]bool, len(req.Repositories))

	for _, spec := range req.Repositories {
		if ctx.Err() != nil {
			fail("cancelled", "処理が中断されました")
			return
		}
		// Deduplicate defensively; the extension already normalises.
		if seen[spec] {
			continue
		}
		seen[spec] = true

		result := op(runner, spec)
		recordResult(&summary, result.Status)
		if err := writer.Write(result); err != nil {
			fmt.Fprintf(stderr, "host: cannot write result: %v\n", err)
			return
		}
	}

	_ = writer.Write(protocol.Done{
		Type:      protocol.TypeDone,
		RequestID: req.RequestID,
		Summary:   summary,
	})
}

// recordResult counts one repository outcome into the summary.
func recordResult(summary *protocol.Summary, status string) {
	switch status {
	case protocol.StatusSuccess:
		summary.Success++
	case protocol.StatusSkipped:
		summary.Skipped++
	case protocol.StatusConflict:
		summary.Conflict++
	default:
		summary.Failed++
	}
}
