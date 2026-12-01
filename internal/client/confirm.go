package client

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"vmlab/internal/protocol"
)

// interactive reports whether the client may ask a question: both stdin
// and stdout are terminals. Tests replace it.
var interactive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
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

// send makes a request. When the daemon refuses it until confirmed, and
// the client may ask, it asks once and sends it again with confirm. A no
// is ExitError 1 and Ctrl-C ExitError 130, after "nothing changed".
func send(cmd *cobra.Command, socket string, jsonOutput bool, r protocol.Request) (protocol.Response, error) {
	response, err := RPC(cmd.Context(), socket, r)
	if err != nil || response.OK || !response.NeedsConfirm || r.Confirm || jsonOutput || !interactive() {
		return response, err
	}
	if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s [y/N] ", confirmQuestion(r)); err != nil {
		return response, err
	}
	answer, err := ask(cmd.Context(), cmd.InOrStdin())
	if err != nil {
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab: nothing changed")
		return response, &ExitError{130, err}
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "vmlab: nothing changed")
		return response, &ExitError{1, fmt.Errorf("cancelled")}
	}
	r.Confirm = true
	return RPC(cmd.Context(), socket, r)
}

// confirmQuestion says what a confirmed request would destroy.
func confirmQuestion(r protocol.Request) string {
	name := printable(r.Name)
	switch r.Operation {
	case protocol.HostInit:
		return "Create the configured storage root?"
	case protocol.TemplateRemove:
		return "Remove template " + name + " and its disk?"
	case protocol.VMDestroy:
		return "VM " + name + " isn't disposable. Destroy it, with its disks and any 9P share?"
	case protocol.VMTPMReset:
		return "VM " + name + " isn't disposable. Discard its TPM's keys and identity?"
	}
	return "Continue?"
}
