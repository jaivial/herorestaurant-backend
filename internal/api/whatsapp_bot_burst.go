package api

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// Coordination id: wa_bot_burst_coalesce_v1
//
// WhatsApp customers often split one request into several quick messages
// ("hola" / "quería reservar" / "el sábado para 4"). Running one agent turn
// per message produced parallel, contradictory replies and racing booking
// tools. Messages of the same conversation are now:
//   1. serialized: one turn at a time per (restaurant, sender);
//   2. coalesced: a turn waits for a short quiet window (botBurstWindow) and
//      takes every message received meanwhile as ONE customer turn.
// Each message is still recorded individually in the transcript.

// A var so tests can shrink the quiet window.
var botBurstWindow = 2500 * time.Millisecond

// botProviderCooldown is how long a conversation waits before its next turn
// after a transient provider failure burned every retry
// (wa_bot_llm_cooldown_v1). Prod 2026-12-11 17:01: the customer's next
// message one second later hit the same 529 overload and also died. The
// queued messages are not lost: the worker simply starts the next turn
// after the cooldown. A var so tests can shrink it.
var botProviderCooldown = 45 * time.Second

// botProviderNoticeWindow deduplicates the management notice of a provider
// failure per conversation: one notice per window, however many turns the
// outage eats (wa_bot_llm_retry_v1).
const botProviderNoticeWindow = 15 * time.Minute

type botBurstQueue struct {
	pending []botWebhookMessage
	running bool
	last    time.Time
}

type botBurstCoalescer struct {
	mu     sync.Mutex
	queues map[string]*botBurstQueue
	// cooldownUntil and providerNoticeAt live OUTSIDE the queues on
	// purpose: a queue is deleted when its worker drains, but the cooldown
	// must survive that (the next message may arrive one second later and
	// start a fresh worker). In-memory only: the backend is a single
	// process, and a restart simply forgets pending cooldowns/notices.
	// Coordination id: wa_bot_llm_cooldown_v1
	cooldownUntil    map[string]time.Time
	providerNoticeAt map[string]time.Time
}

func newBotBurstCoalescer() *botBurstCoalescer {
	return &botBurstCoalescer{
		queues:           map[string]*botBurstQueue{},
		cooldownUntil:    map[string]time.Time{},
		providerNoticeAt: map[string]time.Time{},
	}
}

// markCooldown makes the conversation wait d before its next turn starts.
// Other conversations are unaffected; queued messages are kept.
func (c *botBurstCoalescer) markCooldown(key string, d time.Duration) {
	if c == nil || d <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cooldownUntil == nil {
		c.cooldownUntil = map[string]time.Time{}
	}
	now := time.Now()
	for k, until := range c.cooldownUntil { // opportunistic sweep, bounds the map
		if !until.After(now) {
			delete(c.cooldownUntil, k)
		}
	}
	c.cooldownUntil[key] = now.Add(d)
}

// claimProviderNotice reports whether the management notice for this
// conversation may be sent now, recording the claim. releaseProviderNotice
// undoes a claim whose send failed so a later turn can notify again.
func (c *botBurstCoalescer) claimProviderNotice(key string) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.providerNoticeAt == nil {
		c.providerNoticeAt = map[string]time.Time{}
	}
	now := time.Now()
	for k, at := range c.providerNoticeAt {
		if now.Sub(at) >= botProviderNoticeWindow {
			delete(c.providerNoticeAt, k)
		}
	}
	if _, seen := c.providerNoticeAt[key]; seen {
		return false
	}
	c.providerNoticeAt[key] = now
	return true
}

func (c *botBurstCoalescer) releaseProviderNotice(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.providerNoticeAt, key)
	c.mu.Unlock()
}

// botMarkProviderCooldown arms the per-conversation cooldown after a
// transient provider failure exhausted its retries.
func (s *Server) botMarkProviderCooldown(restaurantID int, msg botWebhookMessage) {
	s.botBursts.markCooldown(botBurstKey(restaurantID, msg.Sender), botProviderCooldown)
	botCheckpoint("wa_bot_llm_cooldown_v1", "restaurant_id=%d sender=%s cooldown_s=%d", restaurantID, msg.Sender, int(botProviderCooldown.Seconds()))
}

// enqueue adds a message; it returns true when the caller must start the
// worker for this conversation (no worker is running yet).
func (c *botBurstCoalescer) enqueue(key string, msg botWebhookMessage) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	q := c.queues[key]
	if q == nil {
		q = &botBurstQueue{}
		c.queues[key] = q
	}
	q.pending = append(q.pending, msg)
	q.last = time.Now()
	if q.running {
		return false
	}
	q.running = true
	return true
}

// release drops a conversation queue without processing it (load shedding).
func (c *botBurstCoalescer) release(key string) {
	c.mu.Lock()
	delete(c.queues, key)
	c.mu.Unlock()
}

func botBurstKey(restaurantID int, sender string) string {
	// Group threads coalesce per group (wa_bot_group_mention_v1), not per
	// member, so several mentions queued at once form one burst.
	return fmt.Sprintf("%d:%s", restaurantID, botConversationKey(sender))
}

// take waits for the quiet window and returns the burst (nil = done; the
// worker must exit and the queue is released).
func (c *botBurstCoalescer) take(key string) []botWebhookMessage {
	for {
		c.mu.Lock()
		q := c.queues[key]
		if q == nil || len(q.pending) == 0 {
			delete(c.queues, key)
			c.mu.Unlock()
			return nil
		}
		wait := botBurstWindow - time.Since(q.last)
		// wa_bot_llm_cooldown_v1: after a provider failure the next turn of
		// THIS conversation waits out the cooldown; the burst (and every
		// message arriving meanwhile) is kept, not dropped.
		if until, cooling := c.cooldownUntil[key]; cooling {
			if rem := time.Until(until); rem > wait {
				wait = rem
			} else if rem <= 0 {
				delete(c.cooldownUntil, key)
			}
		}
		if wait <= 0 {
			burst := q.pending
			q.pending = nil
			c.mu.Unlock()
			return burst
		}
		c.mu.Unlock()
		time.Sleep(wait)
	}
}

// botMergeBurst folds a burst into one message: texts joined by newlines, the
// last message id/push name kept, voice notes flagged when any was audio.
func botMergeBurst(burst []botWebhookMessage) botWebhookMessage {
	out := burst[len(burst)-1]
	if len(burst) == 1 {
		return out
	}
	parts := make([]string, 0, len(burst))
	transcribed := false
	for _, m := range burst {
		if t := strings.TrimSpace(m.Text); t != "" {
			parts = append(parts, t)
		}
		transcribed = transcribed || m.Transcribed
	}
	out.Text = strings.Join(parts, "\n")
	out.Transcribed = transcribed
	out.Burst = len(burst)
	return out
}

// botRunConversationWorker drains the conversation queue, one turn per burst.
func (s *Server) botRunConversationWorker(restaurantID int, sender string) {
	key := botBurstKey(restaurantID, sender)
	// "escribiendo…" from the first message until the worker drains: covers
	// the burst window, transcription and the agent turn (wa_bot_typing_v1).
	stopTyping := s.botStartTyping(restaurantID, sender)
	defer stopTyping()
	for {
		burst := s.botBursts.take(key)
		if burst == nil {
			return
		}
		// wa_bot_inbound_queue_v1: the queue rows of this burst. Captured
		// before the compaction below (kept := burst[:0] reuses the array).
		queueIDs := botBurstIDs(burst)
		s.botInboundClaim(restaurantID, queueIDs)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		for i := range burst {
			burst[i] = s.botPrepareInbound(ctx, restaurantID, burst[i])
		}
		kept := burst[:0]
		for _, m := range burst {
			if strings.TrimSpace(m.Text) != "" {
				kept = append(kept, m)
			}
		}
		if len(kept) > 0 {
			msg := botMergeBurst(kept)
			if msg.Burst > 1 {
				botCheckpoint("wa_bot_burst_coalesce_v1", "restaurant_id=%d sender=%s messages=%d", restaurantID, sender, msg.Burst)
			}
			func() {
				ok := false
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("[bot] restaurant=%d sender=%s PANIC recovered: %v", restaurantID, sender, rec)
					}
					// wa_bot_inbound_queue_v1: close this burst's rows.
					state := "done"
					if !ok {
						state = "failed"
					}
					s.botInboundFinish(restaurantID, queueIDs, state)
				}()
				if err := s.botProcessMessage(ctx, restaurantID, msg, kept...); err != nil {
					log.Printf("[bot] restaurant=%d sender=%s error: %v", restaurantID, sender, err)
					return
				}
				ok = true
			}()
		} else {
			// Nothing usable (every message was handled with a fallback
			// during prepare): the rows are answered too.
			s.botInboundFinish(restaurantID, queueIDs, "done")
		}
		cancel()
	}
}

// botPrepareInbound transcribes a voice note (empty Text = nothing usable;
// the customer already received the "escríbemelo" fallback).
func (s *Server) botPrepareInbound(ctx context.Context, restaurantID int, msg botWebhookMessage) botWebhookMessage {
	if msg.Text != "" || !msg.IsAudio || (msg.AudioB64 == "" && msg.MessageID == "") {
		return msg
	}
	s.botReactToMessage(restaurantID, msg, botReactReceived)
	text := s.botTranscribeAudio(ctx, restaurantID, msg)
	msg.AudioB64 = ""
	if text == "" {
		s.botReactToMessage(restaurantID, msg, botReactFailed)
		if gw, ok := s.botGatewayFor(ctx, restaurantID); ok {
			_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, "Perdona, no he podido entender bien el audio. ¿Me lo puedes escribir por aquí, por favor?", "unsupported_content")
		}
		return msg
	}
	s.botReactToMessage(restaurantID, msg, botReactDone)
	msg.Text, msg.Transcribed = text, true
	return msg
}
