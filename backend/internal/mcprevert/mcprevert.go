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

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/mcp"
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
}

// Reverser is the mcp.Reverser revert_call runs.
type Reverser struct {
	d Deps
}

// New returns the Reverser over d. It panics when a dependency is nil.
func New(d Deps) *Reverser {
	if d.Contacts == nil || d.Methods == nil || d.Notes == nil || d.Corrections == nil || d.Assert == nil {
		panic("mcprevert: New needs the contact, contact method, note, interaction correction and assert services")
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
	k := fmt.Sprintf("%s/%s/%s", c.Entity, c.EntityID, c.Field)
	if mcp.Entity(c.Entity) == mcp.EntityHolidayCard {
		var v cardValue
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

	newest := map[string]int{}
	for i, c := range changes {
		newest[c.key()] = i
	}
	var changed []string
	for i, c := range changes {
		if newest[c.key()] != i {
			continue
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

// refuseExistingAssertions refuses a call that changed an assertion that
// existed before it, unless the change accepted a proposal: the knowledge
// store has no inverse for a supersession, a bound, a widening, a
// corroboration, a merge or a rejection, and revert_call writes no state
// back around it.
func refuseExistingAssertions(changes []change) error {
	for _, c := range changes {
		if mcp.Entity(c.Entity) != mcp.EntityAssertion || c.Field != mcp.FieldAssertionState {
			continue
		}
		var before, after service.AssertionState
		if err := json.Unmarshal(c.Previous, &before); err != nil {
			return fmt.Errorf("decode assertion %s previous state: %w", c.EntityID, err)
		}
		if err := json.Unmarshal(c.Current, &after); err != nil {
			return fmt.Errorf("decode assertion %s current state: %w", c.EntityID, err)
		}
		if before.Status == repository.AssertionStatusProposed && after.Status == repository.AssertionStatusAccepted {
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

// cardValue is a holiday card change row's previous or current value.
type cardValue struct {
	Year  int   `json:"year"`
	Value *bool `json:"value"`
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
		return unchanged(c, name, noteValue(n, c.Field))
	case mcp.EntityInteraction:
		return r.interactionChangedSince(ctx, c, name)
	case mcp.EntityHousehold:
		h, err := repository.NewHouseholdRepository(c.q).Get(ctx, c.EntityID)
		if err != nil {
			return gone(err)
		}
		return unchanged(c, name, householdValue(h, c.Field))
	case mcp.EntityHouseholdMember:
		return memberChangedSince(ctx, c)
	case mcp.EntityHolidayCard:
		return cardChangedSince(ctx, c)
	case mcp.EntityAssertion:
		a, err := repository.NewAssertionRepository(c.q).GetAssertionTx(ctx, c.tx, c.EntityID)
		if err != nil {
			return gone(err)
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

// householdValue is what a household change row of field records of h.
func householdValue(h *db.Household, field string) any {
	switch field {
	case mcp.FieldHouseholdEnvelopeName:
		return h.EnvelopeName
	case mcp.FieldHouseholdAddress1:
		return h.Address1
	case mcp.FieldHouseholdAddress2:
		return h.Address2
	case mcp.FieldHouseholdCity:
		return h.City
	case mcp.FieldHouseholdState:
		return h.State
	case mcp.FieldHouseholdZip:
		return h.Zip
	case mcp.FieldHouseholdCountry:
		return h.Country
	}
	return mcp.HouseholdRowOf(service.HouseholdOf(h))
}

// withHouseholdValue is h's fields with field set to value.
func withHouseholdValue(h *db.Household, field, value string) repository.HouseholdFields {
	f := repository.HouseholdFields{
		EnvelopeName: h.EnvelopeName, Address1: h.Address1, Address2: h.Address2,
		City: h.City, State: h.State, Zip: h.Zip, Country: h.Country,
	}
	for name, p := range map[string]*string{
		mcp.FieldHouseholdEnvelopeName: &f.EnvelopeName, mcp.FieldHouseholdAddress1: &f.Address1,
		mcp.FieldHouseholdAddress2: &f.Address2, mcp.FieldHouseholdCity: &f.City,
		mcp.FieldHouseholdState: &f.State, mcp.FieldHouseholdZip: &f.Zip, mcp.FieldHouseholdCountry: &f.Country,
	} {
		if name == field {
			*p = value
		}
	}
	return f
}

// interactionChangedSince checks an interaction the call logged: the row is
// as written, no merge joined it to another interaction, and no removal took
// its contact's participation.
func (r *Reverser) interactionChangedSince(ctx context.Context, c change, name string) (string, error) {
	repo := repository.NewInteractionRepository(c.q)
	i, err := repo.GetInteractionTx(ctx, c.tx, c.EntityID)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Sprintf("interaction %s was deleted", c.EntityID), nil
	}
	if err != nil {
		return "", err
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
// names, and the year it records.
func card(ctx context.Context, c change) (*db.HolidayCard, int, error) {
	v, err := decode[cardValue](c.Current)
	if err != nil {
		return nil, 0, err
	}
	repo := repository.NewHouseholdRepository(c.q)
	if _, err := repo.Get(ctx, c.EntityID); err != nil {
		return nil, 0, err
	}
	row, _, err := repo.LockCard(ctx, c.EntityID, int32(v.Year))
	return row, v.Year, err
}

// cardField is a card row's stored value of field.
func cardField(row *db.HolidayCard, field string) *bool {
	switch field {
	case mcp.FieldHolidayCardSending:
		return row.Sending
	case mcp.FieldHolidayCardSent:
		return &row.Sent
	}
	return &row.Received
}

// cardChangedSince checks a card value the call changed. A card row the
// call created is checked by its values' own change rows, and when it is
// removed, by what it stores then.
func cardChangedSince(ctx context.Context, c change) (string, error) {
	row, year, err := card(ctx, c)
	if errors.Is(err, db.ErrNotFound) {
		return fmt.Sprintf("household %s was deleted", c.EntityID), nil
	}
	if err != nil || c.Field == mcp.FieldRow {
		return "", err
	}
	return unchanged(c, fmt.Sprintf("%s for %d of household %s", c.Field, year, c.EntityID), cardValue{Year: year, Value: cardField(row, c.Field)})
}

// record records one value or row the revert changed.
func record(env mcp.WriteEnv, entity mcp.Entity, id uuid.UUID, field string, previous, current any) {
	env.Record(mcp.Change{Entity: entity, EntityID: id, Field: field, Previous: previous, Current: current})
}

// recordMethods records each method value a method operation changed.
func recordMethods(env mcp.WriteEnv, overwrites []service.MethodOverwrite) {
	for _, o := range overwrites {
		record(env, mcp.EntityContactMethod, o.MethodID, o.Field, o.Previous, o.Current)
	}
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
		err = reverseHousehold(ctx, env, c)
	case mcp.EntityHouseholdMember:
		err = reverseMember(ctx, env, c)
	case mcp.EntityHolidayCard:
		err = reverseCard(ctx, env, c)
	case mcp.EntityAssertion:
		err = r.reverseAssertion(ctx, env, c)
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
	for _, o := range overwrites {
		record(env, mcp.EntityContact, c.EntityID, o.Field, o.Previous, o.Current)
	}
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
	if len(added) > 0 {
		return mcp.RevertConflict([]string{fmt.Sprintf("contact %s, which your write created, gained %s", c.EntityID, strings.Join(added, ", "))})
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
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		record(env, mcp.EntityContactMethod, m.ID, mcp.FieldRow, mcp.MethodRowOf(*m), nil)
	}
	recordMethods(env, overwrites)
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
	if err := r.d.Corrections.RemoveTx(ctx, env.Tx, service.InteractionRemovalRequest{
		InteractionID: *i.InteractionNodeID,
		Everyone:      true,
		Reason:        service.RemovalReasonDidNotHappen,
	}); err != nil {
		return err
	}
	record(env, mcp.EntityInteraction, i.ID, mcp.FieldRow, mcp.InteractionRowOf(i), nil)
	return nil
}

// reverseHousehold deletes a household the call created, once the revert
// took out the contacts and card state the call gave it, or restores a
// household field the call changed. A created household that holds a member
// or card state added since is refused.
func reverseHousehold(ctx context.Context, env mcp.WriteEnv, c change) error {
	repo := repository.NewHouseholdRepository(c.q)
	h, err := repo.Lock(ctx, c.EntityID)
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		members, err := repo.CountMemberships(ctx, h.ID)
		if err != nil {
			return err
		}
		years, err := repo.ListStoredCardYears(ctx, h.ID)
		if err != nil {
			return err
		}
		var added []string
		if members > 0 {
			added = append(added, "members")
		}
		if len(years) > 0 {
			added = append(added, fmt.Sprintf("holiday card state for %v", years))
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
	value, err := decode[string](c.Previous)
	if err != nil {
		return err
	}
	stored, ok := householdValue(h, c.Field).(string)
	if !ok {
		return fmt.Errorf("unknown household field %q", c.Field)
	}
	if stored == value {
		return nil
	}
	if _, err := repo.Update(ctx, h.ID, withHouseholdValue(h, c.Field, value)); err != nil {
		return err
	}
	record(env, mcp.EntityHousehold, h.ID, c.Field, stored, value)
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
func reverseCard(ctx context.Context, env mcp.WriteEnv, c change) error {
	row, year, err := card(ctx, c)
	if err != nil {
		return err
	}
	if c.Field == mcp.FieldRow {
		if row.Sending != nil || row.Sent || row.Received {
			return mcp.RevertConflict([]string{fmt.Sprintf("the %d holiday card of household %s, which your write created, was set since", year, c.EntityID)})
		}
		if err := repository.NewHouseholdRepository(c.q).DeleteCard(ctx, c.EntityID, int32(year)); err != nil {
			return err
		}
		record(env, mcp.EntityHolidayCard, c.EntityID, mcp.FieldRow, mcp.CardRow{Year: year}, nil)
		return nil
	}
	previous, err := decode[cardValue](c.Previous)
	if err != nil {
		return err
	}
	stored := cardField(row, c.Field)
	if reflect.DeepEqual(stored, previous.Value) {
		return nil
	}
	sending, sent, received := row.Sending, row.Sent, row.Received
	switch c.Field {
	case mcp.FieldHolidayCardSending:
		sending = previous.Value
	case mcp.FieldHolidayCardSent:
		sent = previous.Value != nil && *previous.Value
	case mcp.FieldHolidayCardReceived:
		received = previous.Value != nil && *previous.Value
	default:
		return fmt.Errorf("unknown holiday card field %q", c.Field)
	}
	if err := repository.NewHouseholdRepository(c.q).SetCardStored(ctx, c.EntityID, int32(year), sending, sent, received); err != nil {
		return err
	}
	record(env, mcp.EntityHolidayCard, c.EntityID, c.Field, cardValue{Year: year, Value: stored}, previous)
	return nil
}

// reverseAssertion ends an assertion the call created, or a proposal it
// accepted, as the knowledge store ends one: an accepted assertion is
// retracted and a proposed one rejected.
func (r *Reverser) reverseAssertion(ctx context.Context, env mcp.WriteEnv, c change) error {
	a, err := repository.NewAssertionRepository(c.q).GetAssertionTx(ctx, env.Tx, c.EntityID)
	if err != nil {
		return err
	}
	before := mcp.AssertionRowOf(a)
	switch a.Status {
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
	record(env, mcp.EntityAssertion, c.EntityID, mcp.FieldAssertionState, before, mcp.AssertionRowOf(a))
	return nil
}
