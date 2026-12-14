package mcpresearch

import (
	"context"
	"fmt"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// identifierKind is one type of identifier a submission takes: whether it is
// given in person.handles, rather than in person.emails or person.phones, and
// the stored method types it is looked up among.
type identifierKind struct {
	handle   bool
	searches []repository.ContactMethodType
}

// lookupTypes is the one table of the identifier types a submission takes
// (MCP-023.lookup-types): a phone is looked up among phone, whatsapp and
// signal methods, and every other identifier among methods of its own type.
// The handle types a submission takes, and the tool text that names them,
// derive from it.
var lookupTypes = map[repository.ContactMethodType]identifierKind{
	repository.ContactMethodEmail:    {searches: []repository.ContactMethodType{repository.ContactMethodEmail}},
	repository.ContactMethodPhone:    {searches: []repository.ContactMethodType{repository.ContactMethodPhone, repository.ContactMethodWhatsApp, repository.ContactMethodSignal}},
	repository.ContactMethodTelegram: {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodTelegram}},
	repository.ContactMethodWhatsApp: {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodWhatsApp}},
	repository.ContactMethodSignal:   {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodSignal}},
	repository.ContactMethodTwitter:  {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodTwitter}},
	repository.ContactMethodDiscord:  {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodDiscord}},
	repository.ContactMethodGChat:    {handle: true, searches: []repository.ContactMethodType{repository.ContactMethodGChat}},
}

// isHandleType reports whether a handle of the type is one a submission
// takes.
func isHandleType(t string) bool {
	return lookupTypes[repository.ContactMethodType(t)].handle
}

// handleTypes are the handle types lookupTypes holds, in
// repository.ContactMethodTypes' order.
var handleTypes = func() []string {
	var names []string
	for _, t := range repository.ContactMethodTypes {
		if isHandleType(string(t)) {
			names = append(names, string(t))
		}
	}
	return names
}()

// Lookup returns the live contacts holding the identifier value of type kind
// as a method of a type lookupTypes names for kind, each by id with its full
// name. The value is normalized for each type searched as the database
// trigger normalizes a stored method of that type, and found exactly. A kind
// the table does not name is an error.
func Lookup(ctx context.Context, tx pgx.Tx, identity *repository.IdentityRepository, kind repository.ContactMethodType, value string) (map[uuid.UUID]string, error) {
	k, ok := lookupTypes[kind]
	if !ok {
		return nil, fmt.Errorf("mcpresearch: no lookup for identifier type %q", kind)
	}
	contacts := map[uuid.UUID]string{}
	for _, t := range k.searches {
		matches, err := identity.FindContactMethodsByValueTx(ctx, tx, []string{string(t)},
			repository.NormalizeContactMethodValueForUniqueness(string(t), value))
		if err != nil {
			return nil, fmt.Errorf("look up %s among %s methods: %w", kind, t, err)
		}
		for _, m := range matches {
			contacts[m.ContactID] = m.ContactName
		}
	}
	return contacts, nil
}
