package mcpresearch

import (
	"context"
	"fmt"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// lookupTypes is the one table of the stored method types an identifier of
// each type is looked up among (MCP-023.lookup-types): a phone among phone,
// whatsapp and signal methods, and every other identifier among methods of
// its own type. Its keys are the identifier types a submission takes.
var lookupTypes = map[repository.ContactMethodType][]repository.ContactMethodType{
	repository.ContactMethodEmail:    {repository.ContactMethodEmail},
	repository.ContactMethodPhone:    {repository.ContactMethodPhone, repository.ContactMethodWhatsApp, repository.ContactMethodSignal},
	repository.ContactMethodTelegram: {repository.ContactMethodTelegram},
	repository.ContactMethodWhatsApp: {repository.ContactMethodWhatsApp},
	repository.ContactMethodSignal:   {repository.ContactMethodSignal},
	repository.ContactMethodTwitter:  {repository.ContactMethodTwitter},
	repository.ContactMethodDiscord:  {repository.ContactMethodDiscord},
	repository.ContactMethodGChat:    {repository.ContactMethodGChat},
}

// Lookup returns the live contacts holding the identifier value of type kind
// as a method of a type lookupTypes names for kind, each by id with its full
// name. The value is normalized for each type searched as the database
// trigger normalizes a stored method of that type, and found exactly. A kind
// the table does not name is an error.
func Lookup(ctx context.Context, tx pgx.Tx, identity *repository.IdentityRepository, kind repository.ContactMethodType, value string) (map[uuid.UUID]string, error) {
	types, ok := lookupTypes[kind]
	if !ok {
		return nil, fmt.Errorf("mcpresearch: no lookup for identifier type %q", kind)
	}
	contacts := map[uuid.UUID]string{}
	for _, t := range types {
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
