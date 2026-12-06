package telegram

import (
	"context"

	"github.com/rs/zerolog/log"
)

// SyncOnConnect is the sequence TelegramManager runs at the start of each
// client session it starts. It reads the dialog list, which records the peer
// identity of every private dialog (TGM-031) and depends on no history
// configuration; fetches history only when a chat config still needs it or
// none exists (first connect); then reconciles (TGM-032): identity matching
// for every unmatched peer, aggregation of unprocessed messages, and a
// discovery-candidate refresh. The reconcile runs whatever the backfill state, so messages stored before their
// peer's identity was known are matched once the dialog list supplies it.
// Each failure is logged and the sequence goes on.
func SyncOnConnect(ctx context.Context, backfiller *Backfiller, matcher *PeerMatcher, engine *AggregationEngine) {
	syncHistory(ctx, backfiller)
	if err := matcher.MatchAllUnmatched(ctx); err != nil {
		log.Warn().Err(err).Msg("telegram: batch identity matching failed")
	}
	if err := engine.AggregateAll(ctx); err != nil {
		log.Warn().Err(err).Msg("telegram: batch aggregation failed")
	}
	if err := matcher.UpdateDiscoveryCandidates(ctx); err != nil {
		log.Warn().Err(err).Msg("telegram: discovery candidate update failed")
	}
}

// syncHistory discovers dialogs, then backfills their history when
// Backfiller.needsHistory says it is needed. Only the history decision and the
// backfill read the chat configs and the backfill horizon, so a failure there
// never stops discovery from recording peer identities.
func syncHistory(ctx context.Context, backfiller *Backfiller) {
	discovered, err := backfiller.discoverDialogs(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("telegram: dialog discovery failed")
		return
	}
	backfill, err := backfiller.needsHistory(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("telegram: failed to check backfill state")
		return
	}
	if !backfill {
		return
	}
	if err := backfiller.backfillDialogs(ctx, discovered); err != nil {
		log.Warn().Err(err).Msg("telegram: backfill failed")
	}
}
