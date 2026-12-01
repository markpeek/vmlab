package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"vmlab/internal/protocol"
)

// interactive reports whether the client may ask a question: both stdin
// and stdout are terminals. Tests replace it.
var interactive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// runSelection holds the flags that pick runs.
type runSelection struct {
	vm, olderThan string
	orphaned, all bool
}

func (s *runSelection) flags(cmd *cobra.Command, remove bool) {
	f := cmd.Flags()
	f.StringVar(&s.vm, "vm", "", "Runs of this VM name")
	f.BoolVar(&s.orphaned, "orphaned", false, "Runs of VMs that were destroyed or replaced by a newer VM of the same name")
	f.StringVar(&s.olderThan, "older-than", "", "Runs collected more than this long ago, such as 30d or 12h")
	if remove {
		f.BoolVar(&s.all, "all", false, "Every run")
	}
}

func (s *runSelection) request(operation protocol.Operation, names []string) protocol.Request {
	return protocol.Request{
		Version:   protocol.Version,
		Operation: operation,
		Name:      s.vm,
		Runs:      names,
		OlderThan: s.olderThan,
		Orphaned:  s.orphaned,
		All:       s.all,
	}
}

func runListCommand(socket *string, jsonOutput *bool) *cobra.Command {
	var selection runSelection
	cmd := &cobra.Command{
		Use:   "list [RUN...]",
		Short: "List collected runs, their size and whose they are",
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := RPC(cmd.Context(), *socket, selection.request(protocol.RunList, args))
			if err != nil {
				return err
			}
			return output(cmd, *jsonOutput, protocol.RunList, "", false, response)
		},
	}
	selection.flags(cmd, false)
	return cmd
}

func runRemoveCommand(socket *string, jsonOutput *bool) *cobra.Command {
	var selection runSelection
	var confirm bool
	cmd := &cobra.Command{
		Use:   "remove [RUN...]",
		Short: "Delete collected runs, by name or with filters, and the kernel files only they keep",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && selection.vm == "" && !selection.orphaned && selection.olderThan == "" && !selection.all {
				return fmt.Errorf("name the runs to remove, or select them with --vm, --orphaned, --older-than or --all")
			}
			if len(args) > 0 && (selection.vm != "" || selection.orphaned || selection.olderThan != "" || selection.all) {
				return fmt.Errorf("name runs or give filters, not both")
			}
			if selection.all && (selection.vm != "" || selection.orphaned || selection.olderThan != "") {
				return fmt.Errorf("--all can't be combined with filters")
			}
			request := selection.request(protocol.RunRemove, args)
			if !confirm && *jsonOutput {
				// The daemon's refusal is the JSON answer, with
				// needs_confirm; run list shows what would go.
				response, err := RPC(cmd.Context(), *socket, request)
				if err != nil {
					return err
				}
				return output(cmd, true, protocol.RunRemove, "", false, response)
			}
			if !confirm {
				previewed, err := previewRemoval(cmd, *socket, *jsonOutput, &selection, args)
				if err != nil || previewed == nil {
					return err
				}
				// Remove exactly the runs that were shown: filters
				// sent again could match runs that appeared or aged
				// past the cutoff while the question waited.
				request = selection.request(protocol.RunRemove, previewed)
				request.Name, request.OlderThan, request.Orphaned, request.All = "", "", false, false
			}
			request.Confirm = true
			response, err := RPC(cmd.Context(), *socket, request)
			if err != nil {
				return err
			}
			return output(cmd, *jsonOutput, protocol.RunRemove, "", false, response)
		},
	}
	selection.flags(cmd, true)
	cmd.Flags().BoolVar(&confirm, "confirm", false, "Remove without asking; without it, the runs are listed and, in a terminal, removed only after a yes")
	return cmd
}

// previewRemoval lists the runs a removal would delete, for people. In a
// terminal it asks once and, on a yes, returns the names of the runs it
// listed; elsewhere it exits 2, so the same command line is the preview.
func previewRemoval(cmd *cobra.Command, socket string, jsonOutput bool, selection *runSelection, names []string) ([]string, error) {
	list := selection.request(protocol.RunList, names)
	list.All = false
	response, err := RPC(cmd.Context(), socket, list)
	if err != nil {
		return nil, err
	}
	if !response.OK {
		return nil, output(cmd, jsonOutput, protocol.RunList, "", false, response)
	}
	var runs protocol.Runs
	if err = json.Unmarshal(response.Data, &runs); err != nil {
		return nil, err
	}
	if len(runs.Runs) == 0 {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "no runs match")
		return nil, err
	}
	if err = render(cmd.OutOrStdout(), jsonOutput, protocol.RunList, response); err != nil {
		return nil, err
	}
	these := "these " + plural(len(runs.Runs), "run")
	if len(runs.Runs) == 1 {
		these = "this run"
	}
	question := fmt.Sprintf("Remove %s (%s, plus %s of kernel files)?", these, sizeLabel(runs.Bytes), sizeLabel(runs.StoreBytes))
	if jsonOutput || !interactive() {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "vmlab: %s Add --confirm to remove them.\n", question)
		return nil, &ExitError{2, fmt.Errorf("run removal requires --confirm")}
	}
	if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s [y/N] ", question); err != nil {
		return nil, err
	}
	answer, err := ask(cmd.Context(), cmd.InOrStdin())
	if err != nil {
		// Interrupted: end the prompt's line first.
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab: nothing removed")
		return nil, &ExitError{130, err}
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a == "y" || a == "yes" {
		previewed := make([]string, 0, len(runs.Runs))
		for _, found := range runs.Runs {
			previewed = append(previewed, found.Name)
		}
		return previewed, nil
	}
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab: nothing removed")
	return nil, &ExitError{1, fmt.Errorf("cancelled")}
}

// ask reads one line of the answer, or returns the context's error when it
// ends first: the client catches SIGINT by cancelling its context, so a
// plain read would ignore Ctrl-C until Enter. The read is left behind; the
// client exits right after.
func ask(ctx context.Context, in io.Reader) (string, error) {
	line := make(chan string, 1)
	go func() {
		answer, _ := bufio.NewReader(in).ReadString('\n')
		line <- answer
	}()
	select {
	case answer := <-line:
		return answer, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// sizeLabel writes a size in MiB, or GiB with one decimal from 1 GiB.
func sizeLabel(n uint64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%dM", (n+(1<<20)-1)>>20)
}

// renderRuns prints one line per run, newest first, and the total.
func renderRuns(w io.Writer, data json.RawMessage, removed bool) error {
	var runs protocol.Runs
	if err := json.Unmarshal(data, &runs); err != nil {
		return err
	}
	if removed {
		_, err := fmt.Fprintf(w, "removed %s: %s, plus %s of kernel files\n", plural(len(runs.Runs), "run"), sizeLabel(runs.Bytes), sizeLabel(runs.StoreBytes))
		return err
	}
	if len(runs.Runs) == 0 {
		_, err := fmt.Fprintln(w, "no runs")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "RUN\tVM\tCOLLECTED\tSIZE\tDUMP\tANALYZED\tSTATE"); err != nil {
		return err
	}
	for _, found := range runs.Runs {
		dump, analysis := "no", found.Analysis
		if found.Dump {
			dump = "yes"
		}
		if analysis == "" {
			analysis = "-"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", printable(found.Name), printable(found.VM), timeLabel(found.CollectedAt), sizeLabel(found.Bytes), dump, analysis, found.State); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s, %s\n", plural(len(runs.Runs), "run"), sizeLabel(runs.Bytes))
	return err
}
