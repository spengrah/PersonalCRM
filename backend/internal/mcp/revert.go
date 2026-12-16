package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
)

const revertName = "revert_call"

const revertDescription = "Undo one of your own earlier writes, named by its request_id: each value it changed goes back, and each row it created is removed as Spencer would remove it. To undo a batch, or any operation in one, give the batch's request_id: every operation of the batch is undone together. " +
	"If anything the write changed or created has changed since, nothing is undone and the error names what changed. " +
	"To make the write again afterwards, send it with a new request_id."

// Reverser reverses the changes one call recorded, in the revert's
// transaction. It first checks that each row the changes name still holds
// what the call wrote, and refuses with a *ToolError naming each row that
// changed since. It then reverses the changes newest first, through the
// services the GUI's routes use, and records through env.Record each value it
// restores and each row it removes.
type Reverser interface {
	Revert(ctx context.Context, env WriteEnv, changes []repository.MCPChange) error
}

// NotRevertible marks a write tool revert_call refuses, with why: a sentence
// the refusal gives the agent.
func NotRevertible(t Tool, why string) Tool {
	t.notRevertible = why
	return t
}

type revertInput struct {
	WriteCall
	TargetRequestID string `json:"target_request_id" jsonschema:"The request_id you sent with the write to revert."`
}

// revertResult names the write reverted and what the revert changed.
type revertResult struct {
	Tool    string          `json:"tool"`
	Changes []revertedValue `json:"changes"`
}

// revertedValue is one value the revert restored, or one row it removed,
// which has no field. Year names a holiday card's year.
type revertedValue struct {
	Entity  Entity    `json:"entity"`
	ID      uuid.UUID `json:"id"`
	Field   string    `json:"field,omitempty"`
	Year    int       `json:"year,omitempty"`
	Removed bool      `json:"removed,omitempty"`
}

// RevertCall is revert_call: it reverses one of the caller's earlier ok write
// calls, named by its request id, through reverser. It refuses a call of a
// tool among tools that is NotRevertible, revert_call itself included. A
// batch may not hold it, so a batch never reverts a call while it writes.
func RevertCall(calls *repository.MCPRepository, reverser Reverser, tools []Tool) Tool {
	if calls == nil || reverser == nil {
		panic("mcp: RevertCall needs the call repository and a reverser")
	}
	why := map[string]string{revertName: "A revert cannot be reverted. Redo the write it reverted with a new request_id instead."}
	reads := map[string]bool{}
	for _, t := range tools {
		if t.notRevertible != "" {
			why[t.name] = t.notRevertible
		}
		reads[t.name] = t.read != nil
	}
	t := newWrite(revertName, revertDescription, RequiresPermission(PermissionCRMWrite), true, nil,
		func(ctx context.Context, w *writeScope, callID uuid.UUID, in revertInput) (any, error) {
			target, err := revertTarget(ctx, calls, w, in.TargetRequestID, why, reads)
			if err != nil {
				return nil, err
			}
			changes := callChanges(target)
			if len(changes) == 0 {
				return nil, &ToolError{Code: "nothing_to_revert", Message: fmt.Sprintf("Your %s call with request_id %q changed nothing, so there is nothing to revert.", target.Call.Tool, in.TargetRequestID)}
			}
			before := len(w.changes)
			if err := reverser.Revert(ctx, w.env(callID), changes); err != nil {
				return nil, err
			}
			if w.recordErr != nil {
				return nil, w.recordErr
			}
			w.reverts = &target.Call.ID
			out := revertResult{Tool: target.Call.Tool, Changes: []revertedValue{}}
			for _, c := range w.changes[before:] {
				// A row the revert itself created, such as the correction
				// assertions an interaction's removal writes, is in the call
				// log but is neither a value restored nor a row removed.
				if c.Field == FieldRow && string(c.Previous) == "null" {
					continue
				}
				v := revertedValue{Entity: Entity(c.Entity), ID: c.EntityID, Field: c.Field}
				if c.Field == FieldRow {
					v.Field, v.Removed = "", true
				}
				if v.Entity == EntityHolidayCard {
					// Each card value the revert records, a removed row's
					// included, names its year in its previous value.
					var card CardRow
					if err := json.Unmarshal(c.Previous, &card); err != nil {
						return nil, fmt.Errorf("decode reverted card year: %w", err)
					}
					v.Year = card.Year
				}
				out.Changes = append(out.Changes, v)
			}
			return out, nil
		})
	t.standalone = true
	return t
}

// revertTarget reads, in w's transaction, the caller's ok call that owns
// requestID with its change rows and children, and refuses one revert_call
// may not reverse.
func revertTarget(ctx context.Context, calls *repository.MCPRepository, w *writeScope, requestID string, why map[string]string, reads map[string]bool) (repository.MCPCallDetail, error) {
	rows, err := calls.ListRequestCallsTx(ctx, w.tx, w.caller.AgentID, requestID)
	if err != nil {
		return repository.MCPCallDetail{}, err
	}
	// A request id names at most one ok write; a read that carried the same
	// id claimed nothing.
	var ok, read *repository.MCPCall
	for i := range rows {
		switch {
		case reads[rows[i].Tool]:
			read = &rows[i]
		case rows[i].Outcome == string(OutcomeOK):
			ok = &rows[i]
		}
	}
	switch {
	case len(rows) == 0:
		return repository.MCPCallDetail{}, &ToolError{Code: "call_not_found", Message: fmt.Sprintf("No write of yours has request_id %q. Give the request_id you sent with your own write; another agent's writes cannot be reverted.", requestID)}
	case ok == nil && read != nil:
		return repository.MCPCallDetail{}, &ToolError{Code: "read_call", Message: fmt.Sprintf("Your call with request_id %q was %s, a read, which changes nothing, so there is nothing to revert. Give the request_id of the write you want to revert.", requestID, read.Tool)}
	case ok == nil:
		return repository.MCPCallDetail{}, &ToolError{Code: "call_failed", Message: fmt.Sprintf("Your call with request_id %q failed, so it changed nothing and there is nothing to revert. Give the request_id of a write of yours that succeeded.", requestID)}
	case !ok.RecordsCreations:
		return repository.MCPCallDetail{}, &ToolError{Code: "not_revertible", Message: "This write was made before revert_call existed, so its record does not hold the rows it created. Tell Spencer what to undo."}
	}
	reverted, err := calls.FindRevertOfTx(ctx, w.tx, ok.ID)
	if err != nil {
		return repository.MCPCallDetail{}, err
	}
	if reverted != nil {
		return repository.MCPCallDetail{}, &ToolError{Code: "already_reverted", Message: fmt.Sprintf("Your write with request_id %q was already reverted. To make it again, send it with a new request_id.", requestID)}
	}
	detail, err := calls.GetCallTx(ctx, w.tx, ok.ID)
	if err != nil {
		return repository.MCPCallDetail{}, err
	}
	for _, c := range append([]repository.MCPCallDetail{detail}, detail.Children...) {
		if reason, refused := why[c.Call.Tool]; refused {
			return repository.MCPCallDetail{}, &ToolError{Code: "not_revertible", Message: fmt.Sprintf("%s calls cannot be reverted. %s", c.Call.Tool, reason)}
		}
	}
	return detail, nil
}

// callChanges is the call's change rows and its children's, in the order
// they were recorded.
func callChanges(d repository.MCPCallDetail) []repository.MCPChange {
	changes := append([]repository.MCPChange{}, d.Changes...)
	for _, child := range d.Children {
		changes = append(changes, child.Changes...)
	}
	return changes
}

// RevertConflict is the refusal of a revert whose rows changed since the
// call. Each of changed names one row or value and how it changed.
func RevertConflict(changed []string) *ToolError {
	msg := "Nothing was reverted: since your write, "
	for i, c := range changed {
		if i > 0 {
			msg += "; "
		}
		msg += c
	}
	return &ToolError{Code: "changed_since", Message: msg + ". Read the current values and correct them with the write tools instead."}
}
