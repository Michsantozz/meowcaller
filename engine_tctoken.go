package meowcaller

import (
	"context"
	"time"

	"github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/types"
)

// tcTokenBucket is how long one issued trusted-contact token covers on the sender's side: a
// new one goes out only once the clock is in a later bucket than the last one issued.
// hypermeow keeps the same value (tctoken.go tcTokenBucketDuration, AB prop tctoken_duration).
const tcTokenBucket = 7 * 24 * time.Hour

// tcTokenIssueTimeout bounds the issue after an offer: it runs beside the call and must not
// outlive it by much.
const tcTokenIssueTimeout = 30 * time.Second

// shouldIssueTCToken reports whether a new trusted-contact token is due for a contact whose
// last one was issued at lastIssued (zero: never).
func shouldIssueTCToken(lastIssued, now time.Time) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/wacore/src/iq/tctoken.rs#L165-L174
	if lastIssued.IsZero() {
		return true
	}
	bucket := int64(tcTokenBucket / time.Second)
	return now.Unix()/bucket > lastIssued.Unix()/bucket
}

// issueTCTokenAfterOffer issues our trusted-contact token to the contact a call was just
// offered to, as WhatsApp Web does after it starts a call: without it the server refuses
// later offers to a contact we never exchanged messages with (nack 463). It is the same
// issue hypermeow makes after a sent message, at the same pace: once per bucket.
func (e *engine) issueTCTokenAfterOffer(cli *whatsmeow.Client, peer, self types.JID) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/cf8a126/src/voip/facade.rs#L2323-L2328
	// A call to our own account never issues a token for it.
	if peer.IsBot() || (peer.User == self.User && peer.Server == self.Server) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), tcTokenIssueTimeout)
	defer cancel()
	di := cli.DangerousInternals()
	storage := di.ResolveTCTokenStorageLID(ctx, peer)
	// The sender's timestamp lives in memory; after a restart the stored one seeds it.
	if stored, err := cli.Store.PrivacyTokens.GetPrivacyToken(ctx, storage); err == nil && stored != nil {
		di.ValidateAndSetTCTokenSenderTS(storage, stored.SenderTimestamp)
	}
	now := time.Now()
	if !shouldIssueTCToken(di.GetTCTokenSenderTS(storage), now) {
		return
	}
	e.c.log.Debug().Str("peer", storage.String()).Msg("issuing our trusted-contact token after the call offer")
	di.IssuePrivacyTokenAndSave(storage, now)
}
