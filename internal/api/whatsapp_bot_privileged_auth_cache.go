package api

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const botPrivilegedAuthTTL = 3 * time.Minute

var botPrivilegedAuthSeen sync.Map // key → time.Time of the last positive member check

func botPrivilegedAuthKey(rid int, group, actor string) string {
	return fmt.Sprintf("%d|%s|%s", rid, group, actor)
}

func botPrivilegedAuthRemember(rid int, group, actor string) {
	botPrivilegedAuthSeen.Store(botPrivilegedAuthKey(rid, group, actor), time.Now())
}

func botPrivilegedAuthCached(rid int, group, actor string) bool {
	v, ok := botPrivilegedAuthSeen.Load(botPrivilegedAuthKey(rid, group, actor))
	if !ok {
		return false
	}
	if time.Since(v.(time.Time)) > botPrivilegedAuthTTL {
		botPrivilegedAuthSeen.Delete(botPrivilegedAuthKey(rid, group, actor))
		return false
	}
	botCheckpoint("wa_bot_gift_cards_v1", "auth_cached restaurant_id=%d", rid)
	return true
}

// botGroupSenderIsMemberOrRecent is the inbound membership gate with the same
// short memory: a positive check is remembered, and a failed provider fetch
// within the TTL of a positive one does not drop the message (QA prod
// 2026-12-01: a request was silently skipped_not_group_member mid-session).
func (s *Server) botGroupSenderIsMemberOrRecent(ctx context.Context, rid int, group, actor string) bool {
	if s.botGroupSenderIsMember(ctx, rid, group, actor) {
		botPrivilegedAuthRemember(rid, group, actor)
		return true
	}
	return botPrivilegedAuthCached(rid, group, actor)
}
