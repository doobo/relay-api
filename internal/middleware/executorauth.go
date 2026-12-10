package middleware

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/util"
)

const executorAuthKey contextKey = 6

// ExecutorAuth is the executor resolved from an aex_ token.
type ExecutorAuth struct {
	Executor *db.AIExecutorRow
}

// ExecutorAuthFrom returns the executor auth context, or nil.
func ExecutorAuthFrom(ctx context.Context) *ExecutorAuth {
	auth, _ := ctx.Value(executorAuthKey).(*ExecutorAuth)
	return auth
}

// ExecutorTokenAuth authenticates /api/ai/executors/* with an executor token.
func ExecutorTokenAuth(limiter *RateLimiter, rateLimit int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := extractBearer(r.Header.Get("Authorization"))
			if raw == "" {
				writeExecutorAuthRequired(w)
				return
			}
			executor, err := db.GetAIExecutorByTokenHash(util.SHA256Hex(raw))
			if err != nil {
				httperr.Write(w, http.StatusInternalServerError, "Internal server error", "internal_error", "internal_error")
				return
			}
			if executor == nil {
				writeExecutorAuthRequired(w)
				return
			}
			if !executor.Enabled {
				httperr.Write(w, http.StatusForbidden, "Executor is disabled", "permission_error", "executor_disabled")
				return
			}
			if executor.TokenExpiresAt > 0 && executor.TokenExpiresAt <= time.Now().UnixMilli() {
				httperr.Write(w, http.StatusUnauthorized, "Executor token has expired", "authentication_error", "executor_token_expired")
				return
			}
			if retry, allowed := limiter.Check("executor:"+strconv.FormatInt(executor.ID, 10), rateLimit); !allowed {
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				httperr.Write(w, http.StatusTooManyRequests, "Rate limit exceeded", "rate_limit_error", "rate_limit_exceeded")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			ctx := context.WithValue(r.Context(), executorAuthKey, &ExecutorAuth{Executor: executor})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeExecutorAuthRequired(w http.ResponseWriter) {
	httperr.Write(w, http.StatusUnauthorized, "Invalid executor token", "authentication_error", "executor_auth_required")
}
