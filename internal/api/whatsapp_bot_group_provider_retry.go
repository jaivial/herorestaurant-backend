package api

import (
	"context"
	"time"
)

// botProviderFetchRetryDelays spaces the retries of fetchAllGroups. The
// provider answers 400 now and then (QA prod 2026-12-01), and right after a
// redeploy the in-memory caches are empty: one failure then dropped a group
// request (own LID unknown → "not mentioned"). Retrying here keeps the
// webhook alive instead of discarding the message.
var botProviderFetchRetryDelays = []time.Duration{700 * time.Millisecond, 2 * time.Second, 4 * time.Second}

func botProviderFetchAllGroupsRetry(ctx context.Context, baseURL, apiKey, instanceName, purpose string) ([]byte, error) {
	raw, err := botProviderFetchAllGroupsWithError(ctx, baseURL, apiKey, instanceName)
	for i := 0; len(raw) == 0 && i < len(botProviderFetchRetryDelays); i++ {
		botCheckpoint("wa_bot_group_provider_retry_v1", "purpose=%s attempt=%d err=%v", purpose, i+2, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(botProviderFetchRetryDelays[i]):
		}
		raw, err = botProviderFetchAllGroupsWithError(ctx, baseURL, apiKey, instanceName)
	}
	return raw, err
}
