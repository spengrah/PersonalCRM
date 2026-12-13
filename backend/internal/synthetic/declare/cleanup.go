package declare

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/synthetic/factory"
	"personal-crm/backend/internal/synthetic/replay"

	"github.com/google/uuid"
)

// Per-namespace cleanup outcomes. Counts plus a single error cannot encode
// partial success, so each namespace reports its own status.
const (
	// StatusCleaned: the ladder ran to completion; Deleted carries the counts.
	StatusCleaned = "cleaned"
	// StatusBusy: an in-flight run holds the namespace reservation. Nothing was
	// deleted; retriable.
	StatusBusy = "busy"
	// StatusPending: unfinalized River jobs still reference the namespace's
	// rows. Nothing was deleted; retriable once they finalize.
	StatusPending = "pending"
	// StatusError: the sweep refused or failed. Nothing was deleted — a guard
	// refused before the ladder, or the ladder's transaction rolled back — so the
	// namespace stays discoverable, occupied and retriable.
	StatusError = "error"
)

// NamespaceCleanup is one effective namespace's outcome.
type NamespaceCleanup struct {
	Status      string           `json:"status"`
	Deleted     map[string]int64 `json:"deleted,omitempty"`
	Descendants []string         `json:"descendants,omitempty"`
	Err         string           `json:"error,omitempty"`
}

// CleanupResult reports what each REQUESTED token expanded to and what happened
// to each EFFECTIVE namespace.
type CleanupResult struct {
	Expansions map[string][]string         `json:"expansions"`
	Results    map[string]NamespaceCleanup `json:"results"`
}

// maxCleanupNamespaces bounds one cleanup request so a repeated call cannot
// multiply DB work.
const maxCleanupNamespaces = 32

// maxSaltAttempt is the highest salt suffix re-salting can mint. The toolkit
// budgets 8 attempts but never uses attempt 8's candidate, so -s7 is the
// ceiling; expansion probes exactly that range.
const maxSaltAttempt = 7

var saltedNamespace = regexp.MustCompile(`-s\d+$`)

// CleanupNamespaces removes the worlds a set of REQUESTED namespace tokens
// resolved to.
//
// Statelessness is the whole point: the seed happened in an earlier request and
// took its in-memory id ledger with it, so every id set here is rebuilt from
// the namespace's own generator-derived tokens.
//
// The protocol mirrors the seed side:
//
//	expand + canonicalize — a requested token may have been re-salted into
//	   <ns>-sN, and the client may never have seen the response that said so, so
//	   each token expands to itself plus its live salted variants. The union is
//	   deduplicated into EFFECTIVE namespaces, so a client sending both the
//	   requested and effective values for one world gets one lock, one ladder,
//	   and one result — never a double acquisition that strands a counted lock.
//	reserve — the same non-blocking advisory lock the seed takes. A held lock
//	   means a seed is in flight: report busy, delete nothing.
//	descendant guard — refuse rather than LIKE-sweep across a live nested world.
//	orphan drain — drop the namespace's own unfinalized jobs from its private
//	   queue, whose client is provably gone (the reservation is held). Nothing
//	   else will ever work them, so leaving them would make the pending gate
//	   below refuse this namespace forever.
//	pending gate — refuse while any unfinalized job on a queue somebody else
//	   works still dereferences the namespace's rows.
//	ladder — FK-ordered deletes in ONE transaction, so a partial failure
//	   deletes nothing at all and every one of the namespace's recovery keys
//	   survives for the retry.
func CleanupNamespaces(ctx context.Context, database *db.Database, namespaces []string, seed uint64) (CleanupResult, error) {
	res := CleanupResult{Expansions: map[string][]string{}, Results: map[string]NamespaceCleanup{}}
	if err := ValidateCleanupNamespaces(namespaces); err != nil {
		return res, err
	}

	support := repository.NewSyntheticSupportRepository(database.Queries)
	effectiveSet := map[string]bool{}
	for _, ns := range namespaces {
		expanded, err := expandNamespace(ctx, support, ns)
		if err != nil {
			return res, err
		}
		res.Expansions[ns] = expanded
		for _, e := range expanded {
			effectiveSet[e] = true
		}
	}

	effective := make([]string, 0, len(effectiveSet))
	for ns := range effectiveSet {
		effective = append(effective, ns)
	}
	sort.Strings(effective)

	for _, ns := range effective {
		res.Results[ns] = cleanNamespace(ctx, database, support, ns, seedOrDefault(seed))
	}
	return res, nil
}

// ValidateCleanupNamespaces checks the request bounds WITHOUT touching the
// database, so a caller can reject at its own boundary. Repeated cleanup must
// not multiply DB work, hence the size cap and the duplicate rejection; the
// token grammar is the laxer one, because cleanup legitimately receives
// EFFECTIVE namespaces that carry a -sN suffix.
func ValidateCleanupNamespaces(namespaces []string) error {
	if len(namespaces) == 0 {
		return fmt.Errorf("%w: no namespaces given", ErrInvalidNamespace)
	}
	if len(namespaces) > maxCleanupNamespaces {
		return fmt.Errorf("%w: %d namespaces exceeds the limit of %d", ErrInvalidNamespace, len(namespaces), maxCleanupNamespaces)
	}
	seen := map[string]bool{}
	for _, ns := range namespaces {
		if err := ValidateNamespaceToken(ns); err != nil {
			return err
		}
		if seen[ns] {
			return fmt.Errorf("%w: %q appears more than once", ErrInvalidNamespace, ns)
		}
		seen[ns] = true
	}
	return nil
}

// expandNamespace maps a REQUESTED token to the EFFECTIVE namespaces it names —
// the worlds that actually exist under it.
//
// A world is identified by its host marker, so the requested token is an
// effective namespace only when it carries one of its own. When it re-salted
// away, the salted variants ARE the effective namespaces and the requested token
// is not a second world: the client's normal [requested, effective] pair must
// canonicalize to ONE entry, one lock, one ladder run.
//
// The exception is the empty case: a token that resolved to nothing at all still
// expands to itself, so a lost-response cleanup gets a real (no-op) sweep and a
// reportable outcome instead of silence — and so an in-flight seed that has not
// published its marker yet is still reported busy rather than missing. That
// sweep is also the backstop for marker-less residue: its 'synth-<ns>-' prefix
// is a superset of every salted variant's, so rows whose marker was lost are
// still reachable by the requested token.
func expandNamespace(ctx context.Context, support *repository.SyntheticSupportRepository, namespace string) ([]string, error) {
	// A token that is ALREADY a salted variant cannot have salted children:
	// re-salting appends to the ORIGINAL token (foo → foo-s1, foo-s2), never to
	// a salted one. Probing would be harmless but pointless.
	if saltedNamespace.MatchString(namespace) {
		return []string{namespace}, nil
	}

	discoverable := func(token string) (bool, error) {
		found, err := namespaceIsDiscoverable(ctx, support, token)
		if err != nil {
			return false, fmt.Errorf("declare: expand namespace %q: %w", namespace, err)
		}
		return found, nil
	}

	var variants []string
	for i := 1; i <= maxSaltAttempt; i++ {
		candidate := fmt.Sprintf("%s-s%d", namespace, i)
		exists, err := discoverable(candidate)
		if err != nil {
			return nil, err
		}
		if exists {
			variants = append(variants, candidate)
		}
	}

	self, err := discoverable(namespace)
	if err != nil {
		return nil, err
	}
	if self || len(variants) == 0 {
		return append([]string{namespace}, variants...), nil
	}
	return variants, nil
}

// namespaceIsDiscoverable reports whether a token names a world that still has
// rows worth sweeping. It is the ONE predicate both the seed side's occupancy
// check and the cleanup side's salt expansion ask, so the two can never disagree
// about whether a namespace exists.
//
// TWO markers, not one, and the second is not redundant. The revoked marker host
// is written first and deleted last, which makes it the primary key to a
// namespace — but the failure-path teardown is best-effort PER STEP, so a run
// whose paired-host delete failed while its marker delete succeeded leaves a LIVE
// paired host under a token nothing can discover. That host holds the
// database-wide singleton slot against every later world that pairs one, and a
// live host outliving the heartbeat threshold opens a staleness breach. Making
// the paired host a discovery key of its own is what lets a later cleanup of the
// REQUESTED token still find and sweep the salted variant it was stranded under.
func namespaceIsDiscoverable(
	ctx context.Context,
	support *repository.SyntheticSupportRepository,
	token string,
) (bool, error) {
	if _, exists, err := support.SelectMacHostIDByHostname(ctx, factory.SyntheticSourcePrefix+token+"-host"); err != nil {
		return false, err
	} else if exists {
		return true, nil
	}
	_, exists, err := support.SelectMacHostIDByHostname(ctx, PairedMacHostname(token))
	return exists, err
}

// cleanNamespace runs the guards and the ladder for ONE effective namespace.
func cleanNamespace(
	ctx context.Context,
	database *db.Database,
	support *repository.SyntheticSupportRepository,
	namespace string,
	seed uint64,
) NamespaceCleanup {
	locks, err := newLockSession(ctx, database)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: err.Error()}
	}
	defer locks.close()

	acquired, err := locks.tryLock(ctx, advisoryKey("declare:"+namespace))
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("reserve namespace: %v", err)}
	}
	if !acquired {
		return NamespaceCleanup{Status: StatusBusy}
	}

	gen := factory.NewGenerator(seed, namespace)
	prefix := gen.Prefix()

	// Descendant guard. A namespace's sweep is prefix-scoped, so a LIVE nested
	// world under it would be destroyed as collateral. Salt variants of this
	// namespace are expansion members, not descendants, and are excluded.
	descendants, err := liveDescendants(ctx, support, namespace, prefix)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: err.Error()}
	}
	if len(descendants) > 0 {
		return NamespaceCleanup{
			Status:      StatusError,
			Descendants: descendants,
			Err:         fmt.Sprintf("refusing to sweep %q: %d live namespace(s) are nested under it", namespace, len(descendants)),
		}
	}

	contactIDs, err := namespaceContactIDs(ctx, support, namespace, prefix)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: err.Error()}
	}
	eventIDs, err := namespaceEventIDs(ctx, support, contactIDs, prefix)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: err.Error()}
	}

	// Orphan drain, BEFORE the pending gate. The harness works only its own
	// private queue, so an unfinalized job left there once its client stopped can
	// never be worked by anyone — and the pending gate would refuse this
	// namespace forever, which is the one outcome that makes residue permanent.
	// Safe precisely here: the reservation is held, so no run owns these rows.
	// Jobs on `default` belong to the live application and are deliberately left
	// alone; they still gate the sweep below, which is correct — someone will
	// work them.
	if _, err := support.DeleteUnfinalizedJobsInQueue(ctx, replay.SyntheticQueueName(namespace), eventIDs, contactIDs); err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("drain orphaned jobs: %v", err)}
	}

	// Pending gate, at Gate-B parity. Deleting rows an unfinalized job still
	// dereferences can fault whichever worker later picks that job up.
	pending, err := support.CountPendingJobsForNamespaceCleanup(ctx, eventIDs, contactIDs)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("pending-job check: %v", err)}
	}
	if pending > 0 {
		return NamespaceCleanup{Status: StatusPending}
	}

	return runLadder(ctx, database, gen, namespace, contactIDs, eventIDs)
}

// namespaceContactIDs is the UNION of the three ways a namespace's contacts can be
// recovered, and it needs all three.
//
// The name prefix reaches rows seeded before ownership was recorded, and rows
// whose ownership record was lost. The ownership record reaches rows whose
// full_name no longer carries the prefix — the contact API lets a test rename a
// seeded contact, and rewrites node.canonical_label to match, so a renamed
// contact is invisible to EVERY name-derived sweep in the ladder. Recovering it
// by id is what keeps the contact, its methods, interactions, tasks, notes and
// person node reachable; without it cleanup would skip all of them, delete the
// namespace's discovery marker, and report "cleaned" over live rows.
//
// The third route reaches contacts the HARNESS NEVER SAW: resolving an import
// candidate makes the product create a contact, and it derives that contact's name
// from the candidate rather than from the namespace — an anarlog_title import
// takes the discovery writer's title-cased token ('Synth-<ns>-…'), a handle-only
// telegram import takes the '@handle'. LIKE is case-sensitive and neither shape
// carries the lower-case prefix, and no ownership record exists because the
// harness did not create the row. The candidate's own crm_contact_id is the only
// link back, so cleanup follows it from the candidates the namespace owns.
func namespaceContactIDs(
	ctx context.Context,
	support *repository.SyntheticSupportRepository,
	namespace, prefix string,
) ([]uuid.UUID, error) {
	byName, err := support.SelectContactIDsByFullNamePrefix(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("select contacts by name prefix: %w", err)
	}
	owned, err := support.SelectNamespaceEntityIDs(ctx, namespace, repository.EntityKindContact)
	if err != nil {
		return nil, fmt.Errorf("select owned contacts: %w", err)
	}
	ownedCandidates, err := support.SelectNamespaceEntityIDs(ctx, namespace, repository.EntityKindExternalContact)
	if err != nil {
		return nil, fmt.Errorf("select owned import candidates: %w", err)
	}
	// The ladder HARD-DELETES what this route returns, so the same-world assumption
	// it once rested on is ENFORCED IN THE PREDICATE rather than assumed from the
	// fixtures — three exclusions, argued in full at the query.
	//
	// ACCEPTED RESIDUAL, recorded so a later reader does not read it as an
	// oversight: a contact in NO namespace's records, created by neither this world
	// nor any other world's candidate, linked to one of our candidates WITH curation
	// (so the link reads 'imported', not 'matched'), is still harvested. Reaching it
	// takes a fixture that links outside its own manifest and curates while doing so.
	// A temporal cutoff would close it and was rejected: contact created_at comes
	// from accelerated.GetCurrentTime while every namespace instant is DB now(), so
	// the two clocks disagree under CRM_ENV=accelerated and the skew fails toward
	// silent permanent leaks rather than loud over-deletion.
	linked, err := support.SelectLinkedContactIDsByExternalContactIDs(ctx, ownedCandidates, namespace)
	if err != nil {
		return nil, fmt.Errorf("select contacts linked from owned import candidates: %w", err)
	}
	// FOURTH route, and it exists because the third one cannot see these rows.
	// An anarlog_title candidate the PRODUCT derived from one of this namespace's
	// meeting notes carries no ownership record, so the sweep above never reads its
	// crm_contact_id — while the ladder's session-uuid delete removes that row, the
	// only thing linking the contact back. The contact's name is the writer's
	// title-cased token, which carries no namespace token, so nothing else reaches
	// it either. Harvest before the delete; the query itself refuses contacts
	// another namespace owns, because the resolve marks siblings by normalized
	// token with no namespace scoping.
	// Same hostname the ladder's host lookup derives, from the same prefix.
	fromSessions, err := support.SelectLinkedContactIDsForHostSessionTitleCandidates(ctx, prefix+"host", namespace)
	if err != nil {
		return nil, fmt.Errorf("select contacts linked from host-session title candidates: %w", err)
	}

	seen := make(map[uuid.UUID]bool, len(byName)+len(owned)+len(linked)+len(fromSessions))
	union := make([]uuid.UUID, 0, len(byName)+len(owned)+len(linked)+len(fromSessions))
	for _, ids := range [][]uuid.UUID{byName, owned, linked, fromSessions} {
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			union = append(union, id)
		}
	}
	return union, nil
}

// liveDescendants returns the hostnames of namespaces nested under this one,
// with this namespace's own salt variants filtered out.
func liveDescendants(ctx context.Context, support *repository.SyntheticSupportRepository, namespace, prefix string) ([]string, error) {
	hostnames, err := support.SelectLiveDescendantHostnames(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("descendant guard for %q: %w", namespace, err)
	}
	var out []string
	for _, hostname := range hostnames {
		token := strings.TrimSuffix(strings.TrimPrefix(hostname, factory.SyntheticSourcePrefix), "-host")
		if token == namespace || isSaltVariantOf(token, namespace) {
			continue // this namespace itself, or one of its expansion members
		}
		out = append(out, hostname)
	}
	return out, nil
}

// isSaltVariantOf reports whether token is exactly "<namespace>-sN" — a variant
// re-salting minted for this namespace, which cleanup expands to and therefore
// owns. Anything else under the prefix (including "<namespace>-s1-more") is a
// genuine descendant.
func isSaltVariantOf(token, namespace string) bool {
	rest, ok := strings.CutPrefix(token, namespace+"-")
	return ok && saltSuffix.MatchString(rest)
}

// namespaceEventIDs is the UNION of the two event classes a declaration can
// produce: cascade events referencing one of its contacts, and adapter-direct
// ROOT events keyed by the namespace-prefixed source_id (an inbound email root
// carries no contact id, so the contact-scoped query alone would miss it and
// both leak the row and break idempotency for a later same-namespace replay).
func namespaceEventIDs(
	ctx context.Context,
	support *repository.SyntheticSupportRepository,
	contactIDs []uuid.UUID,
	prefix string,
) ([]uuid.UUID, error) {
	seen := map[uuid.UUID]bool{}
	var union []uuid.UUID
	add := func(ids []uuid.UUID) {
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			union = append(union, id)
		}
	}

	cascade, err := support.ListEventIdsForContacts(ctx, contactIDs)
	if err != nil {
		return nil, fmt.Errorf("capture cascade event ids: %w", err)
	}
	add(cascade)

	for _, source := range declaredRootEventSources {
		roots, err := support.ListEventIdsBySourceAndSourceIDPrefix(ctx, source, prefix)
		if err != nil {
			return nil, fmt.Errorf("capture root event ids for source %q: %w", source, err)
		}
		add(roots)
	}
	// Meeting-note ingest roots use a production-required UUID-shaped source_id,
	// so their namespace ownership is the derived session UUID prefix rather
	// than the generator prefix used by the other declared root events.
	anarlogRoots, err := support.ListEventIdsBySourceAndSourceIDPrefix(ctx, repository.InteractionSourceAnarlogSessions, anarlogSessionEventPrefix(prefix))
	if err != nil {
		return nil, fmt.Errorf("capture anarlog session root event ids: %w", err)
	}
	add(anarlogRoots)
	return union, nil
}

// declaredRootEventSources are the sources whose adapters publish ns-prefixed
// ROOT events for the entity kinds the vocabulary can currently declare. It
// grows with the vocabulary: every declarable class owes a namespace-recoverable
// cleanup step in the PR that makes it declarable.
//
// The two ingest sources are here because an external_contact.upserted replay
// publishes a ROOT event that carries no CRM contact id, so the contact-scoped
// query alone cannot see it and the event would leak.
var declaredRootEventSources = []string{
	repository.InteractionSourceEmail,
	SourceICloudContacts,
	SourceAnarlogHumans,
}

// runLadder executes the FK-ordered deletes in ONE transaction and returns
// per-class counts.
//
// ALL-OR-NOTHING, and that is the load-bearing property rather than a tidiness
// preference. Cleanup is STATELESS: it runs in a later request than the seed, so
// every id set it works from is DERIVED at the top of this function — contacts
// from the ownership records and the name prefix, events from those contacts,
// venue nodes from those contacts' interactions, the host from the namespace
// prefix. Several of those derivations read rows the ladder itself deletes, so a
// ladder that kept going after a failure would destroy the recovery key of a
// step that had not run yet: with the claim delete failed and the event delete
// done, no later cleanup can reconstruct those event ids, and the orphaned
// claims (event_consumer_claim has no FK to event) are unreachable forever; with
// the interaction delete done and the venue delete failed, the only link back to
// the venue nodes is gone. The retry would then sweep what it could still see
// and report "cleaned" over rows nothing can ever find again — precisely the
// undiscoverable-residue-plus-false-report outcome this whole path exists to
// prevent.
//
// One transaction makes the invariant unconditional and independent of the step
// ORDER: after any failure NOTHING was deleted, so the namespace is byte-identical
// to what the seed left, every derivation source is intact, and a retry can
// finish the job. The step loop therefore also stops at the first failure — after
// a failed statement the transaction is aborted and every further query would
// fail with 25P02 anyway.
//
// MARKER RETENTION falls out of the same property: the host row (which expansion
// and the descendant guard use to DISCOVER this namespace) and the ownership
// records (which find contacts whose names no longer carry the prefix) are
// deleted in the same transaction as everything else, so a failed sweep leaves
// the namespace both discoverable and occupied.
func runLadder(
	ctx context.Context,
	database *db.Database,
	gen *factory.Generator,
	namespace string,
	contactIDs []uuid.UUID,
	eventIDs []uuid.UUID,
) NamespaceCleanup {
	tx, err := database.Pool.Begin(ctx)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("begin cleanup transaction: %v", err)}
	}
	// Rolls back every path that does not reach the commit below, and is a no-op
	// once the commit has landed.
	defer func() { _ = tx.Rollback(ctx) }()

	support := repository.NewSyntheticSupportRepository(database.Queries.WithTx(tx))
	prefix := gen.Prefix()
	deleted := map[string]int64{"mac_hosts": 0, "mac_host_pairing_tokens": 0, "meeting_notes": 0}
	var firstErr error

	failStep := currentCleanupFailStep()
	step := func(label string, fn func() (int64, error)) {
		if firstErr != nil {
			return // aborted: the transaction is unusable and will roll back
		}
		if failStep == label {
			firstErr = fmt.Errorf("cleanup %s: injected failure", label)
			return
		}
		n, err := fn()
		if err != nil {
			firstErr = fmt.Errorf("cleanup %s: %w", label, err)
			return
		}
		deleted[label] += n
	}

	// Captured BEFORE the interaction delete removes the only link to them.
	venueIDs, err := support.SelectVenueNodeIDsForContacts(ctx, contactIDs)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("select venue nodes: %v", err)}
	}
	// The namespace's OWNED import candidates. Read here, with every other
	// derivation, because a read issued after a failed statement would return 25P02
	// instead of an answer.
	ownedCandidateIDs, err := support.SelectNamespaceEntityIDs(ctx, namespace, repository.EntityKindExternalContact)
	if err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("select owned import candidates: %v", err)}
	}
	// Harvest the revoked synthetic host BEFORE deleting interactions: phone_call
	// rows reference interactions, while their host-scoped cleanup needs this id.
	var hostID uuid.UUID
	var hostExists bool
	if hostID, hostExists, err = support.SelectMacHostIDByHostname(ctx, prefix+"host"); err != nil {
		return NamespaceCleanup{Status: StatusError, Err: fmt.Sprintf("cleanup host lookup: %v", err)}
	}

	step("event_consumer_claims", func() (int64, error) {
		return support.DeleteEventConsumerClaimsByEventIds(ctx, eventIDs)
	})
	if hostExists {
		step("phone_calls", func() (int64, error) {
			err := repository.NewPhoneCallRepository(database.Queries.WithTx(tx)).HardDeleteByMacHost(ctx, hostID)
			return 0, err
		})
	}
	step("interactions", func() (int64, error) {
		return support.DeleteInteractionsByContactIds(ctx, contactIDs)
	})
	step("events", func() (int64, error) {
		return support.DeleteEventsByIds(ctx, eventIDs)
	})
	step("comms_messages", func() (int64, error) {
		return support.DeleteCommsMessagesByExternalIDPrefix(ctx, prefix)
	})
	step("messages_messages", func() (int64, error) {
		return support.DeleteMessagesMessageByGuidPrefix(ctx, prefix)
	})
	step("calendar_events", func() (int64, error) {
		return support.DeleteCalendarEventsByGcalEventIDPrefix(ctx, prefix)
	})
	// external_identity survives a contact delete via ON DELETE SET NULL, so it
	// must be cleared FIRST or it pollutes future matching. Three sweeps: the
	// string identifiers, the namespace's phone digits, and the source_id backstop.
	step("external_identities", func() (int64, error) {
		return support.DeleteExternalIdentitiesByIdentifierPrefix(ctx, prefix)
	})
	step("external_identities", func() (int64, error) {
		return support.DeleteExternalIdentitiesByIdentifierPrefix(ctx, gen.SyntheticPhonePrefix())
	})
	step("external_identities", func() (int64, error) {
		return support.DeleteExternalIdentitiesBySourceIDPrefix(ctx, prefix)
	})
	// Fourth sweep: the identities a POST-IMPORT HOOK derived from this
	// namespace's own candidates. Importing or linking a telegram candidate makes
	// the hook write an identity keyed by (source='telegram', source_id = the
	// candidate's bare decimal peer id) with the handle as its identifier — and
	// the synthetic handle normalizes to 'synth_<ns>_<n>' with underscores, so
	// NEITHER the identifier sweep nor the source_id sweep above reaches it. It
	// has to go, twice over: the contact delete below would orphan it via ON
	// DELETE SET NULL, and while it survived it would occupy this namespace's
	// telegram peer band and force a later run to re-salt. Runs BEFORE the
	// owned-candidate external_contact delete, which removes the rows it reads.
	step("external_identities", func() (int64, error) {
		return support.DeleteIdentitiesForOwnedCandidates(ctx, ownedCandidateIDs)
	})
	// Two sweeps under one label, the shape external_identities already uses: the
	// ns-prefixed source_ids, then the namespace's ownership records — which are
	// the ONLY thing that reaches a telegram peer id or an anarlog_title digest,
	// neither of which carries a prefix to match on.
	step("external_contacts", func() (int64, error) {
		return support.DeleteExternalContactsBySourceIDPrefix(ctx, prefix)
	})
	step("external_contacts", func() (int64, error) {
		return support.DeleteExternalContactsByIds(ctx, ownedCandidateIDs)
	})
	// Third sweep under the same label, and the recovery for the ONE window the two
	// above cannot cover. The telegram writer commits its candidate in its own
	// transaction and the ownership record is a separate statement afterwards, so a
	// crash in between leaves a row with a bare decimal peer-id source_id: nothing
	// for the prefix sweep, no record for the id sweep. The peer BAND is the key
	// that window cannot lose — derived from the namespace hash alone, so cleanup
	// rebuilds it statelessly, and it is the same derivation replay.BandsFree calls
	// occupancy, which is what would otherwise force every later run of this
	// namespace to re-salt around the stranded row.
	step("external_contacts", func() (int64, error) {
		return support.DeleteTelegramCandidatesInPeerBand(ctx, gen.PeerBandStart(), gen.PeerBandEnd())
	})
	// Every replayed Telegram message writes its peer's identity to
	// telegram_peer, which has no namespace column. The peer band is the key
	// stateless cleanup can rebuild, the same band replay.BandsFree checks, so
	// a leftover identity would otherwise make a later run of this namespace
	// re-salt.
	step("telegram_peers", func() (int64, error) {
		return support.DeleteTelegramPeersInPeerBand(ctx, gen.PeerBandStart(), gen.PeerBandEnd())
	})
	// The judgments of the namespace's threads reference its venue nodes, and a
	// judgment's outcomes reference its contacts, whose delete would cascade the
	// outcome rows away from the nodes and assertions this step finds them by.
	step("judgments", func() (int64, error) {
		return support.DeleteJudgmentsForThreads(ctx, venueIDs)
	})
	step("contact_tasks", func() (int64, error) {
		return support.DeleteContactTasksByContactIds(ctx, contactIDs)
	})
	step("contact_methods", func() (int64, error) {
		return support.DeleteContactMethodsByContactIds(ctx, contactIDs)
	})
	step("notes", func() (int64, error) {
		return support.DeleteNotesByContactIds(ctx, contactIDs)
	})
	step("contacts", func() (int64, error) {
		return support.DeleteContactsByIds(ctx, contactIDs)
	})
	// A household created through the product from a namespace contact carries
	// the namespace prefix in its envelope name.
	step("households", func() (int64, error) {
		return support.DeleteHouseholdsByEnvelopePrefix(ctx, prefix)
	})
	// The assertion→node FK is RESTRICT, so assertions go before the nodes.
	step("assertions", func() (int64, error) {
		var total int64
		for _, contactID := range contactIDs {
			n, err := support.DeleteAssertionsForNode(ctx, contactID)
			total += n
			if err != nil {
				return total, err
			}
		}
		return total, nil
	})
	step("nodes", func() (int64, error) {
		return support.DeleteNodesByIds(ctx, contactIDs)
	})
	step("nodes", func() (int64, error) {
		return support.DeleteNodesByLabelPrefix(ctx, prefix)
	})
	// Venue nodes carry an empty canonical_label, so neither node sweep above
	// finds them. The delete keeps its NOT-EXISTS-interaction guard.
	step("venue_nodes", func() (int64, error) {
		return support.DeleteVenueNodesByIds(ctx, venueIDs)
	})

	// The LIVE paired host, if this world declared one. It is a SECOND mac_host row
	// alongside the revoked marker below, and it is the one that matters most:
	// while it survives it holds the database-wide singleton slot against every
	// later world that pairs one, and the staleness watchdog — which runs every
	// five minutes against live hosts — opens a heartbeat breach that lights a
	// global banner other specs assert is quiet.
	//
	// Recovered by its deterministic hostname, because cleanup is stateless: the
	// seed took its in-memory ledger away with the request that created it. The
	// name deliberately does NOT end in "-host" (see PairedMacHostname) so the
	// descendant guard above cannot mistake it for a nested live namespace.
	//
	// Both lookups are READS inside the same transaction, so they must not run once
	// a statement has failed — the transaction is aborted and every query after
	// that point returns 25P02 instead of an answer.
	var pairedHostID uuid.UUID
	var pairedExists bool
	if firstErr == nil {
		pairedHostID, pairedExists, err = support.SelectMacHostIDByHostname(ctx, PairedMacHostname(namespace))
		if err != nil {
			firstErr = fmt.Errorf("cleanup paired host lookup: %w", err)
		}
	}
	if pairedExists {
		// The CONSUMED pairing token the host was paired with, BEFORE the host
		// delete. consumed_host_id is ON DELETE SET NULL and is the token's only
		// recovery key — the service returns the plaintext and the expiry, never the
		// row id, and only a hash is stored — so a host deleted first strands the row
		// permanently. The production janitor sweeps unconsumed tokens only, so it
		// cannot stand in. Deliberately not the whole-table test delete, which would
		// destroy a concurrent world's token.
		step("mac_host_pairing_tokens", func() (int64, error) {
			return support.DeletePairingTokensByConsumedHostID(ctx, pairedHostID)
		})
		// The host itself, AFTER the external_contact steps above:
		// external_contact.host_id is ON DELETE SET NULL, so deleting the host first
		// would orphan this world's ingest candidates from every host-scoped route.
		step("mac_hosts", func() (int64, error) {
			return support.DeleteMacHostByID(ctx, pairedHostID)
		})
	}

	if hostExists {
		// The anarlog_title candidates the PRODUCT derived from those notes.
		// Resolving an orphan session upserts one per unmatched title token, with
		// the writer's SHA-256 source_id and the bare token as its display_name —
		// nothing namespace-derived, no ownership record, and the harness never saw
		// the id. metadata.session_uuid is the only route back, so this runs before
		// the notes that carry it are deleted. It rides the external_contacts label
		// because that is the table it empties.
		step("external_contacts", func() (int64, error) {
			return support.DeleteTitleCandidatesForHostSessions(ctx, hostID)
		})
		// Meeting notes hang off the host by a SET NULL fk, so they go first.
		step("meeting_notes", func() (int64, error) {
			return 0, support.DeleteMeetingNotesByHostID(ctx, hostID)
		})
		step("mac_hosts", func() (int64, error) {
			return support.DeleteMacHostByID(ctx, hostID)
		})
	}
	// The ownership records are the OTHER discovery mechanism, so they go with
	// the marker. A sweep that dropped them without dropping the rows they point
	// at would leave a renamed contact unreachable by any route at all — which
	// the transaction, not the ordering, is what actually prevents.
	step("namespace_entities", func() (int64, error) {
		return support.DeleteNamespaceEntities(ctx, namespace)
	})
	// The private queue's own row, which the harness's producer upserted on
	// start. Without this every declared seed would leave one behind.
	step("river_queues", func() (int64, error) {
		return support.DeleteRiverQueue(ctx, replay.SyntheticQueueName(namespace))
	})

	if firstErr != nil {
		return NamespaceCleanup{
			Status: StatusError,
			Err: fmt.Sprintf("%v (nothing was deleted — the whole sweep rolled back, so namespace %q stays discoverable, occupied and fully recoverable by a retry)",
				firstErr, namespace),
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return NamespaceCleanup{
			Status: StatusError,
			Err:    fmt.Sprintf("commit cleanup transaction: %v (nothing was deleted; namespace %q stays recoverable)", err, namespace),
		}
	}

	return NamespaceCleanup{Status: StatusCleaned, Deleted: deleted}
}
