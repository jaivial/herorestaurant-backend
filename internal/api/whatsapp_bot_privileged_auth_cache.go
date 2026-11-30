package api

import (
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
