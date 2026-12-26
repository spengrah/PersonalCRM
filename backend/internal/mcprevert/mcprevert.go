// Package mcprevert reverses an MCP write call for revert_call. It reads only
// the call's change rows: it checks that every row they name still holds what
// the call wrote, then reverses them, newest first, through the services the
// GUI's routes use, in the revert's transaction.
package mcprevert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
	"personal-crm/backend/internal/mcpcontacts"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Deps are the services a reversal writes through.
type Deps struct {
	Contacts    *service.ContactService
	Methods     *service.ContactMethodService
	Notes       *service.NoteService
	Corrections *service.InteractionCorrectionService
	Assert      *service.AssertService
	Households  *service.HouseholdService
}

// Reverser is the mcp.Reverser revert_call runs.
type Reverser struct {
	d Deps
}

// New returns the Reverser over d. It panics when a dependency is nil.
func New(d Deps) *Reverser {
	if d.Contacts == nil || d.Methods == nil || d.Notes == nil || d.Corrections == nil || d.Assert == nil || d.Households == nil {
		panic("mcprevert: New needs the contact, contact method, note, interaction correction, assert and household services")
	}
	return &Reverser{d: d}
}

// change is one change row being reversed, with the repositories of the
// revert's transaction.
type change struct {
	repository.MCPChange
	tx pgx.Tx
	q  *db.Queries
}

// key names the value a change row records: two rows with one key record
// two changes of one value, and only the newer one's current value is what
// the row must still hold.
func (c change) key() string {
	field := c.Field
	if field == mcp.FieldContactInteractionClock {
		// The clock a logged interaction left is the contact's clock, so the
		// newest of it and a cadence change's clock is the one compared.
		field = mcp.FieldContactClock
	}
	k := fmt.Sprintf("%s/%s/%s", c.Entity, c.EntityID, field)
	if mcp.Entity(c.Entity) == mcp.EntityHolidayCard {
		var v mcp.CardValue
		// best-effort: an undecodable value keys without a year, and check reports the decode error.
		_ = json.Unmarshal(c.Current, &v)
		k += fmt.Sprintf("/%d", v.Year)
	}
	return k
}

// Revert implements mcp.Reverser.
func (r *Reverser) Revert(ctx context.Context, env mcp.WriteEnv, rows []repository.MCPChange) error {
	q := db.New(env.Tx)
	changes := make([]change, len(rows))
	for i, row := range rows {
		changes[i] = change{MCPChange: row, tx: env.Tx, q: q}
	}
	if err := refuseExistingAssertions(changes); err != nil {
		return err
	}
	if err := refuseCadenceWithInteraction(changes); err != nil {
		return err
	}
	if err := refuseClosedFollowUp(changes); err != nil {
		return err
	}

	newest := map[string]int{}
	for i, c := range changes {
		newest[c.key()] = i
	}
	var changed []string
	for i, c := range changes {
		if newest[c.key()] != i {
			continue
		}
		if c.Field == mcp.FieldRow {
			left, err := leftByCall(changes, i)
			if err != nil {
				return fmt.Errorf("check %s %s: %w", c.Entity, c.EntityID, err)
			}
			c.Current = left
		}
		since, err := r.changedSince(ctx, c)
		if err != nil {
			return fmt.Errorf("check %s %s %s: %w", c.Entity, c.EntityID, c.Field, err)
		}
		if since != "" {
			changed = append(changed, since)
		}
	}
	if len(changed) > 0 {
		return mcp.RevertConflict(changed)
	}

	for i := len(changes) - 1; i >= 0; i-- {
		if err := r.reverse(ctx, env, changes[i]); err != nil {
			return err
		}
	}
	return nil
}

// leftByCall is what the row the change at i created must hold now: the row
// as the call created it, with each value a later change row of the same
// call set to that value, as when one batch operation creates a household
// and a later one sets its state line.
func leftByCall(changes []change, i int) (json.RawMessage, error) {
	var row map[string]json.RawMessage
	if err := json.Unmarshal(changes[i].Current, &row); err != nil {
		return nil, err
	}
	for _, later := range changes[i+1:] {
		if later.Entity != changes[i].Entity || later.EntityID != changes[i].EntityID {
			continue
		}
		// An assertion's state row holds several of the row's values; any
		// other field change holds one.
		if mcp.Entity(later.Entity) != mcp.EntityAssertion || later.Field != mcp.FieldAssertionState {
			row[later.Field] = later.Current
			continue
		}
		var state map[string]json.RawMessage
		if err := json.Unmarshal(later.Current, &state); err != nil {
			return nil, err
		}
		for k, v := range state {
			row[k] = v
		}
	}
	return json.Marshal(row)
}

// refuseCadenceWithInteraction refuses a call that both changed a contact's
// cadence and logged an interaction with that contact (decision
// 20261216T050958Z-927188e41432). Reversing the two newest first removes the
// interaction under the call's cadence, so the GUI's removal reconciles the
// due date and the awaiting-reply window under the wrong cadence, and the
// revert would report success with a wrong date.
func refuseCadenceWithInteraction(changes []change) error {
	cadence := map[uuid.UUID]bool{}
	for _, c := range changes {
		if mcp.Entity(c.Entity) == mcp.EntityContact && c.Field == mcp.FieldContactCadence {
			cadence[c.EntityID] = true
		}
	}
	for _, c := range changes {
		if mcp.Entity(c.Entity) != mcp.EntityInteraction || c.Field != mcp.FieldRow {
			continue
		}
		var row mcp.InteractionRow
		if err := json.Unmarshal(c.Current, &row); err != nil {
			return fmt.Errorf("decode interaction %s: %w", c.EntityID, err)
		}
		if cadence[row.ContactID] {
			return &mcp.ToolError{
				Code: "not_revertible",
				Message: fmt.Sprintf("Your write changed the cadence of contact %s and logged an interaction with them, which revert_call cannot reverse together. Nothing was reverted. Tell Spencer to correct it in the GUI.",
					row.ContactID),
			}
		}
	}
	return nil
}

// refuseClosedFollowUp refuses a skip_cycle call that completed a pending
// follow-up reminder: closing a follow-up task (and enqueuing its Todoist
// close) has no inverse, so revert_call refuses and directs the agent to
// undo_skip to restore contact_by alone.
func refuseClosedFollowUp(changes []change) error {
	for _, c := range changes {
		if mcp.Entity(c.Entity) == mcp.EntityContact && c.Field == mcp.FieldContactFollowUpClosed {
			return &mcp.ToolError{
				Code:    "not_revertible",
				Message: fmt.Sprintf("Your skip_cycle call closed a pending follow-up reminder for contact %s that cannot be reopened. Nothing was reverted. Call undo_skip to restore the cadence contact_by date alone.", c.EntityID),
			}
		}
	}
	return nil
}

// refuseExistingAssertions refuses a call that changed an assertion that
// existed before it: the knowledge store has no inverse for a supersession,
// a bound, a widening, a corroboration, a merge or a rejection, and
// revert_call writes no state back around it. An assertion the call created,
// or a proposal it accepted through review_proposal, is the call's own to
// end.
func refuseExistingAssertions(changes []change) error {
	created := map[uuid.UUID]bool{}
	accepted := map[uuid.UUID][2]service.AssertionState{}
	for _, c := range changes {
		if mcp.Entity(c.Entity) != mcp.EntityAssertion {
			continue
		}
		switch c.Field {
		case mcp.FieldRow:
			created[c.EntityID] = true
		case mcp.FieldAssertionReviewed:
			var before, after mcp.AssertionRow
			if err := json.Unmarshal(c.Previous, &before); err != nil {
				return fmt.Errorf("decode reviewed proposal %s: %w", c.EntityID, err)
			}
			if err := json.Unmarshal(c.Current, &after); err != nil {
				return fmt.Errorf("decode reviewed proposal %s: %w", c.EntityID, err)
			}
			// Only an acceptance that left the proposal accepted is the call's
			// to end: one the store merged into an existing fact superseded the
			// proposal, and its state change is refused below.
			if before.Status == repository.AssertionStatusProposed && after.Status == repository.AssertionStatusAccepted {
				accepted[c.EntityID] = [2]service.AssertionState{before.AssertionState, after.AssertionState}
			}
		}
	}
	for _, c := range changes {
		if mcp.Entity(c.Entity) != mcp.EntityAssertion || c.Field != mcp.FieldAssertionState || created[c.EntityID] {
			continue
		}
		var before, after service.AssertionState
		if err := json.Unmarshal(c.Previous, &before); err != nil {
			return fmt.Errorf("decode assertion %s previous state: %w", c.EntityID, err)
		}
		if err := json.Unmarshal(c.Current, &after); err != nil {
			return fmt.Errorf("decode assertion %s current state: %w", c.EntityID, err)
		}
		// A reviewed proposal's own acceptance is the call's to end; any other
		// change to it, such as a later operation widening it, is not.
		if review, ok := accepted[c.EntityID]; ok && reflect.DeepEqual(review, [2]service.AssertionState{before, after}) {
			continue
		}
		return &mcp.ToolError{
			Code: "not_revertible",
			Message: fmt.Sprintf("Your write changed fact %s, which existed before it (%s to %s), and a fact's earlier state cannot be restored. Nothing was reverted. Correct the facts with assert_fact or review_proposal.",
				c.EntityID, before.Status, after.Status),
		}
	}
	return nil
}

// sameJSON reports whether recorded, a change row's value, and stored, the
// value a row holds now, are equal as JSON values.
func sameJSON(recorded json.RawMessage, stored any) (bool, error) {
	encoded, err := json.Marshal(stored)
	if err != nil {
		return false, err
	}
	var a, b any
	if err := json.Unmarshal(recorded, &a); err != nil {
		return false, err
	}
	if err := json.Unmarshal(encoded, &b); err != nil {
		return false, err
	}
	return reflect.DeepEqual(a, b), nil
}

// decode decodes a change row's value into a value of type T.
func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

// unchanged returns "" when stored equals the change row's current value,
// and otherwise says, as what, the row changed.
func unchanged(c change, what string, stored any) (string, error) {
	same, err := sameJSON(c.Current, stored)
	if err != nil || same {
		return "", err
	}
	return what + " was changed", nil
}

// changedSince returns "" when the row or value c names still holds what the
// call wrote, and otherwise how it changed.
func (r *Reverser) changedSince(ctx context.Context, c change) (string, error) {
	name := fmt.Sprintf("%s %s", c.Entity, c.EntityID)
	if c.Field != mcp.FieldRow {
		name = fmt.Sprintf("the %s of %s %s", c.Field, c.Entity, c.EntityID)
	}
	gone := func(err error) (string, error) {
		if errors.Is(err, db.ErrNotFound) {
			return fmt.Sprintf("%s %s was deleted", c.Entity, c.EntityID), nil
		}
		return "", err
	}
	switch mcp.Entity(c.Entity) {
	case mcp.EntityContact:
		contact, err := repository.NewContactRepository(c.q).GetContact(ctx, c.EntityID)
		if err != nil {
			return gone(err)
		}
		return unchanged(c, name, contactValue(contact, c.Field))
	case mcp.EntityContactMethod:
		m, err := method(ctx, c)
		if err != nil {
			return gone(err)
		}
		return unchanged(c, name, methodValue(m, c.Field))
	case mcp.EntityNote:
		n, err := repository.NewNoteRepository(c.q).GetNote(ctx, c.EntityID)
		if err != nil {
			return gone(err)
		}
		if _, err := repository.NewContactRepository(c.q).GetContact(ctx, n.ContactID); errors.Is(err, db.ErrNotFound) {
			return fmt.Sprintf("contact %s, whose note %s your write changed, was deleted", n.ContactID, n.ID), nil
		} else if err != nil {
			return "", err
		}
		return unchanged(c, name, noteValue(n, c.Field))
	case mcp.EntityInteraction:
		return r.interactionChangedSince(ctx, c, name)
	case mcp.EntityKnowledgeEntity:
		// A created entity is left in place, so nothing about it is checked.
		return "", nil
	case mcp.EntityHousehold:
		h, err := repository.NewHouseholdRepository(c.q).Get(ctx, c.EntityID)
		if err != nil {
			return gone(err)
		}
		if c.Field == mcp.FieldRow {
			return unchanged(c, name, mcp.HouseholdRowOf(service.HouseholdOf(h)))
		}
		value, ok := service.HouseholdFieldValue(h, c.Field)
		if !ok {
			return "", fmt.Errorf("unknown household field %q", c.Field)
		}
		return unchanged(c, name, value)
	case mcp.EntityHouseholdMember:
		return memberChangedSince(ctx, c)
	case mcp.EntityHolidayCard:
		return cardChangedSince(ctx, c)
	case mcp.EntityAssertion:
		a, err := repository.NewAssertionRepository(c.q).GetAssertionTx(ctx, c.tx, c.EntityID)
		if err != nil {
			return gone(err)
		}
		if c.Field == mcp.FieldAssertionState {
			return unchanged(c, fmt.Sprintf("fact %s", c.EntityID), service.AssertionStateOf(a))
		}
		return unchanged(c, fmt.Sprintf("fact %s", c.EntityID), mcp.AssertionRowOf(a))
	}
	return "", fmt.Errorf("unknown entity %q", c.Entity)
}

// contactValue is what a contact change row of field records of contact.
func contactValue(contact *repository.Contact, field string) any {
	switch field {
	case mcp.FieldContactFullName:
		return contact.FullName
	case mcp.FieldContactCadence:
		return contact.Cadence
	case mcp.FieldContactClock, mcp.FieldContactInteractionClock:
		return service.ContactClockOf(contact)
	case mcp.FieldContactAwaitingReplyUntil:
		return service.UTCPtr(contact.AwaitingReplyUntil)
	}
	return mcp.ContactRowOf(contact)
}

// method reads the method c names, with its row lock.
func method(ctx context.Context, c change) (*repository.ContactMethod, error) {
	repo := repository.NewContactMethodRepository(c.q)
	owner, err := repo.LookupContactMethodOwner(ctx, c.EntityID)
	if err != nil {
		return nil, err
	}
	return repo.GetContactMethodByContactForUpdate(ctx, owner, c.EntityID)
}

func methodValue(m *repository.ContactMethod, field string) any {
	switch field {
	case mcp.FieldMethodValue:
		return m.Value
	case mcp.FieldMethodIsPrimary:
		return m.IsPrimary
	}
	return mcp.MethodRowOf(*m)
}

func noteValue(n *repository.Note, field string) any {
	if field == mcp.FieldNoteBody {
		return n.Body
	}
	return mcp.NoteRowOf(n)
}

// interactionChangedSince checks an interaction the call logged: the row is
// as written, no later log folded into it, no merge joined it to another
// interaction, and no removal took its contact's participation.
func (r *Reverser) interactionChangedSince(ctx context.Context, c change, name string) (string, error) {
	repo := repository.NewInteractionRepository(c.q)
	i, err := repo.GetInteractionTx(ctx, c.tx, c.EntityID)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Sprintf("interaction %s was deleted", c.EntityID), nil
	}
	if err != nil {
		return "", err
	}
	written, err := decode[mcp.InteractionRow](c.Current)
	if err != nil {
		return "", err
	}
	if i.FoldedLogs != written.FoldedLogs {
		// Another writer's log of the same interaction is this row too, so
		// removing it would remove theirs.
		return fmt.Sprintf("interaction %s was logged again", c.EntityID), nil
	}
	if since, err := unchanged(c, name, mcp.InteractionRowOf(i)); since != "" || err != nil {
		return since, err
	}
	if i.InteractionNodeID == nil {
		return "", fmt.Errorf("interaction %s has no interaction node", i.ID)
	}
	tree, err := repo.GetInteractionTreeTx(ctx, c.tx, *i.InteractionNodeID)
	if err != nil {
		return "", err
	}
	if len(tree.Nodes) != 1 {
		return fmt.Sprintf("interaction %s was merged with another", c.EntityID), nil
	}
	participants, err := repo.ListInteractionParticipantsTx(ctx, c.tx, tree.Root)
	if err != nil {
		return "", err
	}
	for _, p := range participants {
		if p.ContactID == i.ContactID {
			return "", nil
		}
	}
	return fmt.Sprintf("interaction %s was removed", c.EntityID), nil
}

// membership is the household the contact belongs to, under its
// membership's row lock, or nil.
func membership(ctx context.Context, c change) (*uuid.UUID, error) {
	held, err := repository.NewHouseholdRepository(c.q).LockMemberships(ctx, []uuid.UUID{c.EntityID})
	if err != nil {
		return nil, err
	}
	if h, ok := held[c.EntityID]; ok {
		return &h, nil
	}
	return nil, nil
}

// memberChangedSince checks a contact the call put in a household: it is
// still there, and the household it left, if any, still exists.
func memberChangedSince(ctx context.Context, c change) (string, error) {
	current, err := membership(ctx, c)
	if err != nil {
		return "", err
	}
	if since, err := unchanged(c, fmt.Sprintf("the household of contact %s", c.EntityID), current); since != "" || err != nil {
		return since, err
	}
	previous, err := decode[*uuid.UUID](c.Previous)
	if err != nil || previous == nil {
		return "", err
	}
	if _, err := repository.NewHouseholdRepository(c.q).Get(ctx, *previous); errors.Is(err, db.ErrNotFound) {
		return fmt.Sprintf("household %s, which contact %s left, was deleted", *previous, c.EntityID), nil
	} else if err != nil {
		return "", err
	}
	return "", nil
}

// card reads, under its row lock, the card row a holiday card change row
// names, without inserting one, and the year it records. It returns
// db.ErrNotFound when the household or its card row for the year is gone.
func card(ctx context.Context, c change) (*db.HolidayCard, int, error) {
	v, err := decode[mcp.CardValue](c.Current)
	if err != nil {
		return nil, 0, err
	}
	row, err := repository.NewHouseholdRepository(c.q).LockExistingCard(ctx, c.EntityID, int32(v.Year))
	return row, v.Year, err
}

// cardChangedSince checks a card row the call created or a card value it
// changed. A created row records only its year: the values the call stored
// in it are checked by their own change rows, and removing it refuses a
// value set since.
func cardChangedSince(ctx context.Context, c change) (string, error) {
	row, year, err := card(ctx, c)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Sprintf("the %d holiday card of household %s was deleted", year, c.EntityID), nil
	}
	if err != nil || c.Field == mcp.FieldRow {
		return "", err
	}
	value, ok := service.CardFieldValue(row, c.Field)
	if !ok {
		return "", fmt.Errorf("unknown holiday card field %q", c.Field)
	}
	return unchanged(c, fmt.Sprintf("%s for %d of household %s", c.Field, year, c.EntityID), mcp.CardValue{Year: year, Value: value})
}

// record records one value or row the revert changed.
func record(env mcp.WriteEnv, entity mcp.Entity, id uuid.UUID, field string, previous, current any) {
	env.Record(mcp.Change{Entity: entity, EntityID: id, Field: field, Previous: previous, Current: current})
}

// reverse reverses one change row, recording what it changed. A value
// already back at the row's previous value, which an earlier reversal of the
// same revert can leave, is left alone.
func (r *Reverser) reverse(ctx context.Context, env mcp.WriteEnv, c change) error {
	var err error
	switch mcp.Entity(c.Entity) {
	case mcp.EntityContact:
		err = r.reverseContact(ctx, env, c)
	case mcp.EntityContactMethod:
		err = r.reverseMethod(ctx, env, c)
	case mcp.EntityNote:
		err = r.reverseNote(ctx, env, c)
	case mcp.EntityInteraction:
		err = r.reverseInteraction(ctx, env, c)
	case mcp.EntityHousehold:
		err = r.reverseHousehold(ctx, env, c)
	case mcp.EntityHouseholdMember:
		err = reverseMember(ctx, env, c)
	case mcp.EntityHolidayCard:
		err = r.reverseCard(ctx, env, c)
	case mcp.EntityAssertion:
		err = r.reverseAssertion(ctx, env, c)
	case mcp.EntityKnowledgeEntity:
		// No GUI path removes an entity, and assertion history names it.
	default:
		err = fmt.Errorf("unknown entity %q", c.Entity)
	}
	if err != nil {
		return fmt.Errorf("revert %s %s %s: %w", c.Entity, c.EntityID, c.Field, err)
	}
	return nil
}

func (r *Reverser) reverseContact(ctx context.Context, env mcp.WriteEnv, c change) error {
	repo := repository.NewContactRepository(c.q)
	contact, err := repo.GetContact(ctx, c.EntityID)
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		return r.removeContact(ctx, env, c, contact)
	}
	if c.Field == mcp.FieldContactInteractionClock {
		// Removing the interaction recomputes the clock as the GUI's removal
		// does; the revert records what it recomputed there.
		return nil
	}
	if c.Field == mcp.FieldContactClock {
		previous, err := decode[service.ContactClock](c.Previous)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(service.ContactClockOf(contact), previous) {
			return nil
		}
		stored, err := r.d.Contacts.RestoreClockTx(ctx, env.Tx, c.EntityID, previous)
		if err != nil {
			return err
		}
		record(env, mcp.EntityContact, c.EntityID, mcp.FieldContactClock, stored, previous)
		return nil
	}
	if c.Field == mcp.FieldContactAwaitingReplyUntil {
		previous, err := decode[*time.Time](c.Previous)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(service.UTCPtr(contact.AwaitingReplyUntil), previous) {
			return nil
		}
		stored, err := r.d.Contacts.RestoreAwaitingReplyUntilTx(ctx, env.Tx, c.EntityID, previous)
		if err != nil {
			return err
		}
		record(env, mcp.EntityContact, c.EntityID, mcp.FieldContactAwaitingReplyUntil, stored, previous)
		return nil
	}
	var patch service.ContactPatch
	switch c.Field {
	case mcp.FieldContactFullName:
		name, err := decode[string](c.Previous)
		if err != nil {
			return err
		}
		patch.FullName = &name
	case mcp.FieldContactCadence:
		cadence, err := decode[*string](c.Previous)
		if err != nil {
			return err
		}
		patch.Cadence, patch.ClearCadence = cadence, cadence == nil
	default:
		return fmt.Errorf("unknown contact field %q", c.Field)
	}
	_, overwrites, err := r.d.Contacts.PatchContactTx(ctx, env.Tx, c.EntityID, patch)
	if err != nil {
		return err
	}
	mcpcontacts.RecordContact(env, c.EntityID, overwrites)
	return nil
}

// removeContact soft-deletes a contact the call created, as the GUI's
// deletion does, once the revert removed the methods the call created with
// it. A contact that holds anything else, added since, is refused, so
// nothing Spencer or another call added is hidden with it.
func (r *Reverser) removeContact(ctx context.Context, env mcp.WriteEnv, c change, contact *repository.Contact) error {
	held, err := repository.NewContactRepository(c.q).CountHoldings(ctx, c.EntityID)
	if err != nil {
		return err
	}
	var added []string
	for _, h := range []struct {
		n    int64
		what string
	}{
		{held.Methods, "contact methods"}, {held.Notes, "notes"}, {held.Interactions, "interactions"},
		{held.Households, "a household"}, {held.Facts, "facts"},
	} {
		if h.n > 0 {
			added = append(added, h.what)
		}
	}
	var since []string
	if len(added) > 0 {
		since = append(since, "gained "+strings.Join(added, ", "))
	}
	if held.Removals > 0 {
		// A removal is a correction, which list_facts does not show, so it
		// is named as the GUI's removal from an interaction.
		since = append(since, "was removed from an interaction")
	}
	if len(since) > 0 {
		return mcp.RevertConflict([]string{fmt.Sprintf("contact %s, which your write created, %s", c.EntityID, strings.Join(since, " and "))})
	}
	if err := r.d.Contacts.DeleteContactTx(ctx, env.Tx, c.EntityID); err != nil {
		return err
	}
	record(env, mcp.EntityContact, c.EntityID, mcp.FieldRow, mcp.ContactRowOf(contact), nil)
	return nil
}

func (r *Reverser) reverseMethod(ctx context.Context, env mcp.WriteEnv, c change) error {
	m, err := method(ctx, c)
	if err != nil {
		return err
	}
	var op service.ContactMethodOperation
	switch c.Field {
	case mcp.FieldRow:
		op = service.ContactMethodOperation{Op: service.MethodOpRemove, MethodID: &m.ID}
	case mcp.FieldMethodValue:
		value, err := decode[string](c.Previous)
		if err != nil || value == m.Value {
			return err
		}
		// A method whose type changed since may not hold its old value: the
		// value is checked as every caller of the method operations checks it.
		if err := service.ValidateContactMethodValueFormat(m.Type, value); err != nil {
			return mcp.RevertConflict([]string{fmt.Sprintf("contact method %s is now of type %s, which cannot hold its earlier value %q", m.ID, m.Type, value)})
		}
		op = service.ContactMethodOperation{Op: service.MethodOpUpdate, MethodID: &m.ID, Type: m.Type, Value: value}
	case mcp.FieldMethodIsPrimary:
		primary, err := decode[bool](c.Previous)
		if err != nil || primary == m.IsPrimary {
			return err
		}
		op = service.ContactMethodOperation{Op: service.MethodOpClearPrimary, MethodID: &m.ID}
		if primary {
			op.Op = service.MethodOpSetPrimary
		}
	default:
		return fmt.Errorf("unknown contact method field %q", c.Field)
	}
	_, overwrites, err := r.d.Methods.ApplyOperationsTx(ctx, env.Tx, m.ContactID, []service.ContactMethodOperation{op})
	if errors.Is(err, service.ErrInvalidOperations) {
		// Such as a value the call replaced that another method of the
		// contact holds since.
		return mcp.RevertConflict([]string{fmt.Sprintf("contact method %s cannot be restored: %s", m.ID, strings.TrimPrefix(err.Error(), service.ErrInvalidOperations.Error()+": "))})
	}
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		record(env, mcp.EntityContactMethod, m.ID, mcp.FieldRow, mcp.MethodRowOf(*m), nil)
	}
	mcpcontacts.RecordMethods(env, overwrites)
	return nil
}

// reverseNote deletes a note the call added, or restores the notepad body an
// append changed, deleting a notepad the append created as the GUI's save of
// an empty notepad does.
func (r *Reverser) reverseNote(ctx context.Context, env mcp.WriteEnv, c change) error {
	repo := repository.NewNoteRepository(c.q)
	n, err := repo.GetNote(ctx, c.EntityID)
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		if err := repo.DeleteNote(ctx, n.ID); err != nil {
			return err
		}
		record(env, mcp.EntityNote, n.ID, mcp.FieldRow, mcp.NoteRowOf(n), nil)
		return nil
	}
	body, err := decode[*string](c.Previous)
	if err != nil || (body != nil && *body == n.Body) {
		return err
	}
	if err := r.d.Notes.RestoreNotepadTx(ctx, env.Tx, n.ContactID, body); err != nil {
		return err
	}
	if body == nil {
		record(env, mcp.EntityNote, n.ID, mcp.FieldRow, mcp.NoteRowOf(n), nil)
		return nil
	}
	record(env, mcp.EntityNote, n.ID, mcp.FieldNoteBody, n.Body, *body)
	return nil
}

// reverseInteraction removes an interaction the call logged as the GUI's
// removal does: everyone's participation, for the reason that it did not
// happen, which recomputes last contacted, cadence and follow-up.
func (r *Reverser) reverseInteraction(ctx context.Context, env mcp.WriteEnv, c change) error {
	i, err := repository.NewInteractionRepository(c.q).GetInteractionTx(ctx, env.Tx, c.EntityID)
	if err != nil {
		return err
	}
	if i.InteractionNodeID == nil {
		return fmt.Errorf("interaction %s has no interaction node", i.ID)
	}
	contacts := repository.NewContactRepository(c.q)
	before, err := contacts.GetContact(ctx, i.ContactID)
	if err != nil {
		return err
	}
	corrections, err := r.d.Corrections.RemoveTx(ctx, env.Tx, service.InteractionRemovalRequest{
		InteractionID: *i.InteractionNodeID,
		Everyone:      true,
		Reason:        service.RemovalReasonDidNotHappen,
	})
	if err != nil {
		return err
	}
	after, err := contacts.GetContact(ctx, i.ContactID)
	if err != nil {
		return err
	}
	if previous, current := service.ContactClockOf(before), service.ContactClockOf(after); !reflect.DeepEqual(previous, current) {
		record(env, mcp.EntityContact, i.ContactID, mcp.FieldContactClock, previous, current)
	}
	record(env, mcp.EntityInteraction, i.ID, mcp.FieldRow, mcp.InteractionRowOf(i), nil)
	// The removal is recorded as the GUI's is, by correction assertions,
	// which the revert created.
	for _, out := range corrections {
		mcp.RecordAssertion(env, out)
	}
	return nil
}

// reverseHousehold deletes a household the call created, once the revert
// took out the contacts and card rows the call gave it, or restores a
// household field the call changed, an empty line included. A created
// household that holds a member or a card row added since is refused.
func (r *Reverser) reverseHousehold(ctx context.Context, env mcp.WriteEnv, c change) error {
	if c.Field != mcp.FieldRow {
		value, err := decode[string](c.Previous)
		if err != nil {
			return err
		}
		stored, err := r.d.Households.RestoreHouseholdFieldTx(ctx, env.Tx, c.EntityID, c.Field, value)
		if err != nil || stored == value {
			return err
		}
		record(env, mcp.EntityHousehold, c.EntityID, c.Field, stored, value)
		return nil
	}
	repo := repository.NewHouseholdRepository(c.q)
	h, err := repo.Lock(ctx, c.EntityID)
	if err != nil {
		return err
	}
	members, err := repo.CountMemberships(ctx, h.ID)
	if err != nil {
		return err
	}
	years, err := repo.ListCardYears(ctx, h.ID)
	if err != nil {
		return err
	}
	var added []string
	if members > 0 {
		added = append(added, "members")
	}
	if len(years) > 0 {
		added = append(added, fmt.Sprintf("holiday cards for %v", years))
	}
	if len(added) > 0 {
		return mcp.RevertConflict([]string{fmt.Sprintf("household %s, which your write created, gained %s", h.ID, strings.Join(added, " and "))})
	}
	if err := repo.Delete(ctx, h.ID); err != nil {
		return err
	}
	record(env, mcp.EntityHousehold, h.ID, mcp.FieldRow, mcp.HouseholdRowOf(service.HouseholdOf(h)), nil)
	return nil
}

// reverseMember puts a contact the call moved back in the household it
// left, or takes it out of the household when it belonged to none.
func reverseMember(ctx context.Context, env mcp.WriteEnv, c change) error {
	previous, err := decode[*uuid.UUID](c.Previous)
	if err != nil {
		return err
	}
	current, err := membership(ctx, c)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(current, previous) {
		return nil
	}
	repo := repository.NewHouseholdRepository(c.q)
	if previous == nil {
		if _, err := repo.RemoveMember(ctx, *current, c.EntityID); err != nil {
			return err
		}
	} else if err := repo.AddMembers(ctx, *previous, []uuid.UUID{c.EntityID}); err != nil {
		return err
	}
	record(env, mcp.EntityHouseholdMember, c.EntityID, mcp.FieldHouseholdMemberHouseholdID, current, previous)
	return nil
}

// reverseCard sets the card field the call changed back to its stored value
// before the call, a Sending choice that was never set included, or deletes
// the year's card row the call created once its values are back, so the
// household leaves that year's list. A created row that stores a value set
// since is refused.
func (r *Reverser) reverseCard(ctx context.Context, env mcp.WriteEnv, c change) error {
	row, year, err := card(ctx, c)
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		if !service.CardStoresNothing(row) {
			return mcp.RevertConflict([]string{fmt.Sprintf("the %d holiday card of household %s, which your write created, was set since", year, c.EntityID)})
		}
		if err := repository.NewHouseholdRepository(c.q).DeleteCard(ctx, c.EntityID, int32(year)); err != nil {
			return err
		}
		record(env, mcp.EntityHolidayCard, c.EntityID, mcp.FieldRow, mcp.CardRow{Year: year}, nil)
		return nil
	}
	previous, err := decode[mcp.CardValue](c.Previous)
	if err != nil {
		return err
	}
	stored, err := r.d.Households.RestoreCardFieldTx(ctx, env.Tx, c.EntityID, year, c.Field, previous.Value)
	if err != nil || reflect.DeepEqual(stored, previous.Value) {
		return err
	}
	record(env, mcp.EntityHolidayCard, c.EntityID, c.Field, mcp.CardValue{Year: year, Value: stored}, previous)
	return nil
}

// reverseAssertion ends an assertion the call created, or a proposal it
// accepted through review_proposal, as the knowledge store ends one: an
// accepted assertion is retracted and a proposed one rejected. A state
// change row ends nothing: refuseExistingAssertions admits one only for an
// assertion the call's row or reviewed change row ends.
func (r *Reverser) reverseAssertion(ctx context.Context, env mcp.WriteEnv, c change) error {
	if c.Field == mcp.FieldAssertionState {
		return nil
	}
	a, err := repository.NewAssertionRepository(c.q).GetAssertionTx(ctx, env.Tx, c.EntityID)
	if err != nil {
		return err
	}
	before := service.AssertionStateOf(a)
	switch a.Status {
	case repository.AssertionStatusSuperseded, repository.AssertionStatusRetracted, repository.AssertionStatusRejected:
		// The call itself ended the assertion it created, as when a later
		// operation of one batch superseded it: the untouched check found it
		// as the call left it, and nothing is restored around the store.
		return nil
	case repository.AssertionStatusAccepted:
		a, err = r.d.Assert.RetractTx(ctx, env.Tx, a.ID)
	case repository.AssertionStatusProposed:
		var out service.AssertOutcome
		out, err = r.d.Assert.RejectTx(ctx, env.Tx, a.ID)
		a = out.Assertion
	default:
		return fmt.Errorf("assertion %s is %s", c.EntityID, a.Status)
	}
	if err != nil {
		return err
	}
	record(env, mcp.EntityAssertion, c.EntityID, mcp.FieldAssertionState, before, service.AssertionStateOf(a))
	return nil
}
