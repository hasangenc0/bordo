package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hasangenc0/bordo/cli/internal/config"
	"github.com/spf13/cobra"
)

// PairCmd returns `bordo pair`: ask the agent for a one-time code that connects a phone.
func PairCmd() *cobra.Command {
	var host string
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Print a one-time code (and link) that connects the phone app to this server",
		Long: `Asks the agent for a pairing code and prints it with a bordo:// link the phone
app can open. The code works once and expires after 10 minutes; the phone trades it
for a token of its own, so you never type the long-lived agent token into it.

--host is the address the PHONE will use to reach the agent (for example
https://agent.example.com). It defaults to agent_url from 'bordo config', which is
usually localhost and no use to a phone.

Paired phones can be listed and revoked on the agent: GET /devices, DELETE /devices/{id}.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			agentURL := cfg.AgentURL
			if agentURL == "" {
				agentURL = "http://localhost:7402"
			}
			// Same credential the chat command uses against the agent.
			token := cfg.AgentToken
			if token == "" {
				token = cfg.Token
			}
			if host == "" {
				host = agentURL
			}
			return runPair(cmd.OutOrStdout(), http.DefaultClient, agentURL, token, host)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "agent address as the phone reaches it (default: agent_url)")
	return cmd
}

type pairStartResp struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	Error     string    `json:"error"`
}

func runPair(w io.Writer, client *http.Client, agentURL, token, host string) error {
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(agentURL, "/")+"/pair/start", bytes.NewReader(nil))
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("reaching the agent at %s: %w", agentURL, err)
	}
	defer resp.Body.Close()
	var out pairStartResp
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("the agent rejected the token: set it with 'bordo config set agent_token <token>'")
	case resp.StatusCode != http.StatusOK || out.Code == "":
		if out.Error != "" {
			return fmt.Errorf("agent said: %s", out.Error)
		}
		return fmt.Errorf("agent returned %s", resp.Status)
	}

	fmt.Fprintf(w, "Pairing code:  %s\n", out.Code)
	fmt.Fprintf(w, "Open on phone: %s\n", PairLink(host, out.Code))
	fmt.Fprintf(w, "Expires in %d minutes, works once.\n", int(time.Until(out.ExpiresAt).Round(time.Minute)/time.Minute))
	if isLocalServer(host) {
		fmt.Fprintln(w, "\nNote: that host is this machine; a phone cannot reach it. Re-run with --host https://<your agent address>.")
	}
	return nil
}

// PairLink is the deep link the phone app registers for.
func PairLink(host, code string) string {
	q := url.Values{}
	q.Set("host", strings.TrimRight(host, "/"))
	q.Set("code", code)
	return "bordo://pair?" + q.Encode()
}
