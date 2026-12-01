package api

import (
	"sync"
	"time"
)

// botGroupMembersStaleOK bounds how old the last proven participant list may
// be to stand in for a failed provider fetch.
const botGroupMembersStaleOK = time.Hour

type botGroupMembersGood struct {
	members botGroupMembers
	at      time.Time
}

var botGroupMembersGoodMu sync.Mutex
var botGroupMembersGoodByKey = map[string]botGroupMembersGood{}

func botGroupMembersRememberGood(key string, m botGroupMembers) {
	botGroupMembersGoodMu.Lock()
	botGroupMembersGoodByKey[key] = botGroupMembersGood{members: m, at: time.Now()}
	botGroupMembersGoodMu.Unlock()
}

func botGroupMembersLastGood(key string) (botGroupMembers, bool) {
	botGroupMembersGoodMu.Lock()
	defer botGroupMembersGoodMu.Unlock()
	g, ok := botGroupMembersGoodByKey[key]
	if !ok || g.members.empty() || time.Since(g.at) > botGroupMembersStaleOK {
		return newBotGroupMembers(), false
	}
	return g.members, true
}
