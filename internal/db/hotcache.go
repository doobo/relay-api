package db

import (
	"sync"
	"sync/atomic"
	"time"
)

// AIResourceGeneration increments on every write to the tables the /v1 hot path
// resolves against (providers, models, model_routes). Higher-level caches such
// as router.Resolver compare this value and drop their entries when it moves,
// so a config change is visible on the very next request without a restart.
var aiResourceGeneration atomic.Uint64

// AIResourceGeneration returns the current generation of the AI routing tables.
func AIResourceGeneration() uint64 { return aiResourceGeneration.Load() }

// invalidateAIResourceCache marks the cached routing data stale. Called by
// every providers/models/model_routes write.
func invalidateAIResourceCache() { aiResourceGeneration.Add(1) }

// API-key cache. Auth runs on every /v1 and /open request while keys only
// change through the admin API, so the hashed-key lookup is cached by positive
// result (an unknown key is never cached, keeping arbitrary bearer strings from
// growing the map) and dropped on any api_keys write.
//
// The hot auth path keys the cache by the raw 32-byte SHA-256 digest, avoiding
// a hex encode on every request. The hex-keyed map stays for callers/tests that
// look up by the stored hash string; both point at the same immutable row.
type apiKeyCacheEntry struct {
	row      APIKeyRow
	lastUsed atomic.Int64
}

func newAPIKeyCacheEntry(key APIKeyRow) *apiKeyCacheEntry {
	entry := &apiKeyCacheEntry{row: key}
	entry.row.lastUsed = &entry.lastUsed
	return entry
}

var (
	apiKeyCacheMu  sync.RWMutex
	apiKeyCache    = make(map[string]*apiKeyCacheEntry)
	apiKeySumCache = make(map[[32]byte]*apiKeyCacheEntry)
)

func cachedAPIKeyEntry(hash string) *apiKeyCacheEntry {
	apiKeyCacheMu.RLock()
	entry := apiKeyCache[hash]
	apiKeyCacheMu.RUnlock()
	return entry
}

func cachedAPIKeySumEntry(sum [32]byte) *apiKeyCacheEntry {
	apiKeyCacheMu.RLock()
	entry := apiKeySumCache[sum]
	apiKeyCacheMu.RUnlock()
	return entry
}

func storeAPIKeyEntry(hash string, key APIKeyRow) *apiKeyCacheEntry {
	entry := newAPIKeyCacheEntry(key)
	apiKeyCacheMu.Lock()
	if existing := apiKeyCache[hash]; existing != nil {
		entry = existing
	} else {
		apiKeyCache[hash] = entry
	}
	apiKeyCacheMu.Unlock()
	return entry
}

func invalidateAPIKeyCache() {
	apiKeyCacheMu.Lock()
	apiKeyCache = make(map[string]*apiKeyCacheEntry)
	apiKeySumCache = make(map[[32]byte]*apiKeyCacheEntry)
	apiKeyCacheMu.Unlock()
}

// Executor token cache. Every executor API request authenticates by token
// hash, which used to be a SQLite lookup with no cache. Mutations invalidate
// the whole cache (executors are few), and presence touches also invalidate so
// the NextAuth read refreshes last_seen_at for the touch throttle.
var (
	executorTokenCacheMu sync.RWMutex
	executorTokenCache   = make(map[string]AIExecutorRow)
)

func cachedExecutorByToken(hash string) (AIExecutorRow, bool) {
	executorTokenCacheMu.RLock()
	row, ok := executorTokenCache[hash]
	executorTokenCacheMu.RUnlock()
	return row, ok
}

func storeExecutorByToken(hash string, row AIExecutorRow) {
	executorTokenCacheMu.Lock()
	executorTokenCache[hash] = row
	executorTokenCacheMu.Unlock()
}

func invalidateExecutorTokenCache() {
	executorTokenCacheMu.Lock()
	executorTokenCache = make(map[string]AIExecutorRow)
	executorTokenCacheMu.Unlock()
}

// Quota counters. The SQL aggregate (APIKeyQuotaUsage) is a scan over the
// key's usage_logs rows; running it on every request is the most expensive
// thing on the auth path once quotas are configured. Counters are loaded once
// from SQLite and then advanced in memory as usage records are recorded.
type quotaCounter struct {
	mu sync.Mutex

	loaded bool

	dayStart   int64
	weekStart  int64
	monthStart int64

	dayReq, dayTok     int
	weekReq, weekTok   int
	monthReq, monthTok int

	// Records recorded before the first load finishes must not be lost when
	// the loaded totals overwrite the counters.
	pendingReq int
	pendingTok int
}

var (
	quotaMu       sync.RWMutex
	quotaCounters = make(map[int64]*quotaCounter)
)

// quotaTrackedKeys records whether a key has any quota limits configured. It is
// populated when the key row is loaded (a key-cache miss), so the relay path can
// skip the quota maps entirely for keys that are not quota-limited. A missing
// entry means "unknown" and is treated as tracked, preserving the behaviour for
// callers that record usage without going through API-key auth.
var quotaTrackedKeys sync.Map // map[int64]bool

// rememberQuotaTracking records whether a key needs quota-counter maintenance.
// When the setting flips (for example an admin adds a quota to a key that had
// none), the in-memory counter is dropped so the next check reloads the real
// totals from SQLite instead of undercounting usage recorded while disabled.
func rememberQuotaTracking(key APIKeyRow) {
	tracked := key.HasQuotaLimits()
	previous, known := quotaTrackedKeys.Swap(key.ID, tracked)
	if known && previous.(bool) != tracked {
		forgetQuotaCounter(key.ID)
	}
}

// clearQuotaTracking drops the hints after the database handle changes; they
// are repopulated the next time each key is loaded.
func clearQuotaTracking() {
	quotaTrackedKeys.Range(func(key, _ any) bool {
		quotaTrackedKeys.Delete(key)
		return true
	})
}

func quotaEntry(keyID int64) *quotaCounter {
	quotaMu.RLock()
	counter := quotaCounters[keyID]
	quotaMu.RUnlock()
	if counter != nil {
		return counter
	}
	quotaMu.Lock()
	defer quotaMu.Unlock()
	if counter = quotaCounters[keyID]; counter == nil {
		counter = &quotaCounter{}
		quotaCounters[keyID] = counter
	}
	return counter
}

func forgetQuotaCounter(keyID int64) {
	quotaMu.Lock()
	delete(quotaCounters, keyID)
	quotaMu.Unlock()
}

// addAPIKeyQuotaUsage advances a key's counters when a usage record is
// recorded. It runs on the relay path (before the async insert is queued) so
// quota enforcement does not wait for the batch writer.
func addAPIKeyQuotaUsage(keyID int64, tokens int) {
	if keyID <= 0 {
		return
	}
	// Most keys have no quota configured; skip the counter bookkeeping (and its
	// per-key lock) for them. An unknown key is treated as tracked so direct
	// recording callers and tests keep the old behaviour.
	if tracked, known := quotaTrackedKeys.Load(keyID); known && !tracked.(bool) {
		return
	}
	counter := quotaEntry(keyID)
	counter.mu.Lock()
	defer counter.mu.Unlock()
	if !counter.loaded {
		counter.pendingReq++
		counter.pendingTok += tokens
		return
	}
	counter.rollLocked(time.Now())
	counter.dayReq++
	counter.dayTok += tokens
	counter.weekReq++
	counter.weekTok += tokens
	counter.monthReq++
	counter.monthTok += tokens
}

// rollLocked resets the counters for periods that have rolled over. Caller
// holds counter.mu.
func (c *quotaCounter) rollLocked(now time.Time) {
	day, week, month := startOfDayMs(now), startOfWeekMs(now), startOfMonthMs(now)
	if c.dayStart != day {
		c.dayReq, c.dayTok = 0, 0
		c.dayStart = day
	}
	if c.weekStart != week {
		c.weekReq, c.weekTok = 0, 0
		c.weekStart = week
	}
	if c.monthStart != month {
		c.monthReq, c.monthTok = 0, 0
		c.monthStart = month
	}
}

// APIKeyQuotaUsageCached is APIKeyQuotaUsage backed by in-memory counters. The
// first call for a key loads the SQLite aggregate; every later call is O(1)
// and includes usage recorded since that load.
func APIKeyQuotaUsageCached(keyID int64) (QuotaUsage, error) {
	counter := quotaEntry(keyID)
	counter.mu.Lock()
	defer counter.mu.Unlock()

	now := time.Now()
	if !counter.loaded {
		usage, err := APIKeyQuotaUsage(keyID)
		if err != nil {
			return QuotaUsage{}, err
		}
		counter.dayReq, counter.dayTok = usage.DayRequests, usage.DayTokens
		counter.weekReq, counter.weekTok = usage.WeekRequests, usage.WeekTokens
		counter.monthReq, counter.monthTok = usage.MonthRequests, usage.MonthTokens
		counter.dayStart = startOfDayMs(now)
		counter.weekStart = startOfWeekMs(now)
		counter.monthStart = startOfMonthMs(now)
		counter.loaded = true
		counter.dayReq += counter.pendingReq
		counter.dayTok += counter.pendingTok
		counter.weekReq += counter.pendingReq
		counter.weekTok += counter.pendingTok
		counter.monthReq += counter.pendingReq
		counter.monthTok += counter.pendingTok
		counter.pendingReq, counter.pendingTok = 0, 0
	} else {
		counter.rollLocked(now)
	}

	return QuotaUsage{
		DayRequests:   counter.dayReq,
		DayTokens:     counter.dayTok,
		WeekRequests:  counter.weekReq,
		WeekTokens:    counter.weekTok,
		MonthRequests: counter.monthReq,
		MonthTokens:   counter.monthTok,
	}, nil
}

// resetHotCaches drops every cache whose contents belong to a database handle.
// It runs on Open/Close so a fresh handle can never serve rows from the
// previous one, and it bumps the generation so resolvers held by the caller
// drop their own entries too.
func resetHotCaches() {
	aiResourceGeneration.Add(1)
	invalidateAPIKeyCache()
	invalidateExecutorTokenCache()
	clearQuotaTracking()
	quotaMu.Lock()
	quotaCounters = make(map[int64]*quotaCounter)
	quotaMu.Unlock()
	resetLiveStats()
	resetConfigStatsCache()
}
