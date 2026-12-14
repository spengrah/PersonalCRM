// Package mcpadmin implements crm-admin's MCP commands: mcp-agent manages
// agents, their grants and their credentials, and mcp-calls shows one call
// whole.
package mcpadmin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
)

// The first words of the argument lists Run takes.
const (
	AgentCommand = "mcp-agent"
	CallsCommand = "mcp-calls"
)

const usage = "usage:\n" +
	"  " + AgentCommand + " create --name <n> --grant <perm>...\n" +
	"  " + AgentCommand + " list\n" +
	"  " + AgentCommand + " grant --name <n> --grant <perm>...\n" +
	"  " + AgentCommand + " ungrant --name <n> --grant <perm>...\n" +
	"  " + AgentCommand + " rotate --name <n>\n" +
	"  " + AgentCommand + " revoke --name <n>\n" +
	"  " + CallsCommand + " show <call id>"

// Run runs the command args names and writes what it printed to stdout. args
// begins with AgentCommand or CallsCommand.
func Run(ctx context.Context, args []string, calls *repository.MCPRepository, stdout io.Writer) error {
	var out strings.Builder
	err := run(ctx, args, calls, &out)
	if _, writeErr := io.WriteString(stdout, out.String()); writeErr != nil {
		return errors.Join(err, fmt.Errorf("write output: %w", writeErr))
	}
	return err
}

func run(ctx context.Context, args []string, calls *repository.MCPRepository, out *strings.Builder) error {
	if len(args) < 2 {
		return errors.New(usage)
	}
	switch args[0] + " " + args[1] {
	case AgentCommand + " create":
		f, err := parseAgentFlags(args, true)
		if err != nil {
			return err
		}
		return create(ctx, calls, out, f)
	case AgentCommand + " grant":
		f, err := parseAgentFlags(args, true)
		if err != nil {
			return err
		}
		if err := changeGrants(ctx, calls, out, f, withGrants); err != nil {
			return err
		}
		warnCallsRead(out, f.grants)
		return nil
	case AgentCommand + " ungrant":
		f, err := parseAgentFlags(args, true)
		if err != nil {
			return err
		}
		return changeGrants(ctx, calls, out, f, withoutGrants)
	case AgentCommand + " rotate":
		f, err := parseAgentFlags(args, false)
		if err != nil {
			return err
		}
		return rotate(ctx, calls, out, f)
	case AgentCommand + " revoke":
		f, err := parseAgentFlags(args, false)
		if err != nil {
			return err
		}
		return revoke(ctx, calls, out, f)
	case AgentCommand + " list":
		if len(args) > 2 {
			return errors.New(usage)
		}
		return list(ctx, calls, out)
	case CallsCommand + " show":
		if len(args) != 3 {
			return errors.New(usage)
		}
		id, err := uuid.Parse(args[2])
		if err != nil {
			return fmt.Errorf("call id %q: %w", args[2], err)
		}
		return show(ctx, calls, out, id)
	}
	return errors.New(usage)
}

// agentFlags are the flags of an mcp-agent verb.
type agentFlags struct {
	name   string
	grants []string
}

// parseAgentFlags parses the flags after args' verb: --name, given exactly
// once, and --grant repeated when withGrants is set.
func parseAgentFlags(args []string, withGrants bool) (agentFlags, error) {
	var f agentFlags
	names := 0
	fs := flag.NewFlagSet(args[0]+" "+args[1], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Func("name", "the agent's name", func(n string) error {
		names++
		if names > 1 {
			return errors.New("--name given more than once")
		}
		f.name = n
		return nil
	})
	if withGrants {
		fs.Func("grant", "a permission", func(p string) error {
			f.grants = append(f.grants, p)
			return nil
		})
	}
	if err := fs.Parse(args[2:]); err != nil {
		return agentFlags{}, fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() > 0 || f.name == "" {
		return agentFlags{}, errors.New(usage)
	}
	return f, nil
}

// checked returns nil when every given string is in the closed set and
// mcp.ValidateGrants finds no rule broken in result, and otherwise an error
// naming each fault.
func checked(given, result []string) error {
	var faults []string
	for _, s := range mcp.ValidateGrants(given).Unknown {
		faults = append(faults, fmt.Sprintf("%q is not a permission", s))
	}
	faults = append(faults, mcp.ValidateGrants(result).Problems...)
	if len(faults) > 0 {
		return fmt.Errorf("refused, nothing stored: %s", strings.Join(faults, "; "))
	}
	return nil
}

// withGrants returns stored with each given string it lacks appended. The
// result is never nil: mcp_agent.grants is NOT NULL.
func withGrants(stored, given []string) []string {
	out := append([]string{}, stored...)
	for _, g := range given {
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out
}

// withoutGrants returns stored without the given strings. The result is never
// nil: mcp_agent.grants is NOT NULL.
func withoutGrants(stored, given []string) []string {
	return slices.DeleteFunc(append([]string{}, stored...), func(s string) bool { return slices.Contains(given, s) })
}

func create(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder, f agentFlags) error {
	grants := withGrants(nil, f.grants)
	if err := checked(f.grants, grants); err != nil {
		return err
	}
	token, keyID, digest, err := mcp.NewToken()
	if err != nil {
		return fmt.Errorf("make token: %w", err)
	}
	agent, err := calls.CreateAgent(ctx, f.name, grants, keyID, digest)
	if err != nil {
		return fmt.Errorf("create agent %s: %w", f.name, err)
	}
	fmt.Fprintf(out, "created agent %s (%s) with grants [%s]\n", text(agent.Name), agent.ID, texts(grants))
	warnCallsRead(out, f.grants)
	printToken(out, token)
	return nil
}

// changeGrants stores the agent's grant set that change makes from its stored
// set and the --grant strings.
func changeGrants(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder, f agentFlags, change func(stored, given []string) []string) error {
	agent, err := calls.GetAgentByName(ctx, f.name)
	if err != nil {
		return fmt.Errorf("find agent %s: %w", f.name, err)
	}
	grants := change(agent.Grants, f.grants)
	if err := checked(f.grants, grants); err != nil {
		return err
	}
	if err := calls.SetGrants(ctx, agent.ID, grants); err != nil {
		return fmt.Errorf("store grants of agent %s: %w", f.name, err)
	}
	fmt.Fprintf(out, "agent %s now has grants [%s]\n", text(agent.Name), texts(grants))
	return nil
}

func rotate(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder, f agentFlags) error {
	agent, err := calls.GetAgentByName(ctx, f.name)
	if err != nil {
		return fmt.Errorf("find agent %s: %w", f.name, err)
	}
	token, keyID, digest, err := mcp.NewToken()
	if err != nil {
		return fmt.Errorf("make token: %w", err)
	}
	if err := calls.RotateCredential(ctx, agent.ID, keyID, digest); err != nil {
		return fmt.Errorf("rotate credential of agent %s: %w", f.name, err)
	}
	fmt.Fprintf(out, "agent %s has a new credential %s; its earlier credentials are revoked\n", text(agent.Name), keyID)
	printToken(out, token)
	return nil
}

func revoke(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder, f agentFlags) error {
	agent, err := calls.GetAgentByName(ctx, f.name)
	if err != nil {
		return fmt.Errorf("find agent %s: %w", f.name, err)
	}
	if err := calls.RevokeAgent(ctx, agent.ID); err != nil {
		return fmt.Errorf("revoke agent %s: %w", f.name, err)
	}
	fmt.Fprintf(out, "agent %s is revoked\n", text(agent.Name))
	return nil
}

// list prints each agent with its grants and its credentials' key ids and
// times. The repository returns no digest here, so none can be printed.
func list(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder) error {
	agents, err := calls.ListAgents(ctx)
	if err != nil {
		return err
	}
	for _, a := range agents {
		fmt.Fprintf(out, "agent %s %s created %s%s\n", text(a.Agent.Name), a.Agent.ID, timestamp(a.Agent.CreatedAt), revoked(a.Agent.RevokedAt))
		fmt.Fprintf(out, "  grants: %s\n", texts(a.Agent.Grants))
		for _, c := range a.Credentials {
			fmt.Fprintf(out, "  credential %s created %s%s\n", c.ID, timestamp(c.CreatedAt), revoked(c.RevokedAt))
		}
	}
	return nil
}

func timestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func revoked(at *time.Time) string {
	if at == nil {
		return ""
	}
	return " revoked " + timestamp(*at)
}

// show prints the call, its change rows and its batch children, every value
// whole.
func show(ctx context.Context, calls *repository.MCPRepository, out *strings.Builder, id uuid.UUID) error {
	detail, err := calls.GetCall(ctx, id)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("no call %s: %w", id, err)
	}
	if err != nil {
		return fmt.Errorf("read call %s: %w", id, err)
	}
	agents, err := calls.ListAgents(ctx)
	if err != nil {
		return err
	}
	// mcp_call.agent_id references mcp_agent, so one agent matches.
	i := slices.IndexFunc(agents, func(a repository.MCPAgentListing) bool { return a.Agent.ID == detail.Call.AgentID })
	fmt.Fprintf(out, "agent: %s (%s)\n", text(agents[i].Agent.Name), detail.Call.AgentID)
	printCall(out, detail, "")
	return nil
}

// printCall prints the call with every line under indent, its children
// further in. Stored text goes through text and stored JSON through
// jsonText, so no stored value can start a line or reach the terminal as a
// control character.
func printCall(out *strings.Builder, d repository.MCPCallDetail, indent string) {
	c := d.Call
	line := func(label, value string) { fmt.Fprintf(out, "%s  %s: %s\n", indent, label, value) }
	optional := func(label string, value *string) {
		if value != nil {
			line(label, text(*value))
		}
	}
	fmt.Fprintf(out, "%scall %s\n", indent, c.ID)
	line("credential", c.CredentialID.String())
	line("tool", text(c.Tool))
	optional("intent", c.Intent)
	line("outcome", text(c.Outcome))
	optional("error code", c.ErrorCode)
	optional("request id", c.RequestID)
	if c.ReplayOf != nil {
		line("replay of", c.ReplayOf.String())
	}
	line("created", timestamp(c.CreatedAt))
	line("duration", fmt.Sprintf("%dms", c.DurationMS))
	line("arguments", jsonText(c.Arguments))
	line("result", jsonText(c.Result))
	for _, ch := range d.Changes {
		fmt.Fprintf(out, "%s  change %s %s field %s\n", indent, text(ch.Entity), ch.EntityID, text(ch.Field))
		fmt.Fprintf(out, "%s    previous: %s\n", indent, jsonText(ch.Previous))
		fmt.Fprintf(out, "%s    current: %s\n", indent, jsonText(ch.Current))
	}
	for _, child := range d.Children {
		printCall(out, child, indent+"  ")
	}
}

// warnCallsRead states what calls:read reads when the requested permissions
// include it.
func warnCallsRead(out *strings.Builder, requested []string) {
	if slices.Contains(requested, string(mcp.PermissionCallsRead)) {
		fmt.Fprintln(out, "warning: calls:read reads every call's arguments, results and previous values, across all categories; it is an operator permission")
	}
}

func printToken(out *strings.Builder, token string) {
	fmt.Fprintf(out, "token (shown once; no command prints it again): %s\n", token)
}

// text returns stored text as a Go-quoted string: whole, on one line, with
// every line break and control character escaped.
func text(s string) string {
	return strconv.Quote(s)
}

// texts returns each string of ss through text, space-separated.
func texts(ss []string) string {
	quoted := make([]string, len(ss))
	for i, s := range ss {
		quoted[i] = text(s)
	}
	return strings.Join(quoted, " ")
}

// jsonText returns stored JSON with every rune strconv.IsPrint rejects
// written as a JSON \u escape, so the JSON stays whole and equal in value.
// The JSON is PostgreSQL's jsonb output: one line, with every character below
// U+0020 already escaped, so each rune it escapes sits inside a JSON string.
func jsonText(raw []byte) string {
	var b strings.Builder
	for _, r := range string(raw) {
		if strconv.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, "\\u%04x", u)
		}
	}
	return b.String()
}
