package middleware

import (
	"context"
	"net/http"
	"strconv"

	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/util"
)

const aiTaskAuthKey contextKey = 5

// AITaskAuth is the task resolved from an AI task token.
type AITaskAuth struct {
	Task *db.AITaskRow
}

// AITaskAuthFrom returns the AI task auth context, or nil for other routes.
func AITaskAuthFrom(ctx context.Context) *AITaskAuth {
	auth, _ := ctx.Value(aiTaskAuthKey).(*AITaskAuth)
	return auth
}

// AITaskTokenAuth authenticates /api/ai/tasks/* requests with the opaque
// per-task token. The handler still compares the path id with Task.ID, so a
// valid token cannot operate on another task.
func AITaskTokenAuth(limiter *RateLimiter, rateLimit int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := extractBearer(r.Header.Get("Authorization"))
			if raw == "" {
				writeAITaskAuthRequired(w)
				return
			}
			task, err := db.GetAITaskByTokenHash(util.SHA256Hex(raw))
			if err != nil {
				httperr.Write(w, http.StatusInternalServerError, "Internal server error", "internal_error", "internal_error")
				return
			}
			if task == nil {
				writeAITaskAuthRequired(w)
				return
			}
			if retry, allowed := limiter.Check("ai-task:"+strconv.FormatInt(task.ID, 10), rateLimit); !allowed {
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				httperr.Write(w, http.StatusTooManyRequests, "Rate limit exceeded", "rate_limit_error", "rate_limit_exceeded")
				return
			}
			// Task responses can contain results and a token-scoped view; never
			// let a cache serve one caller's task to another.
			w.Header().Set("Cache-Control", "no-store")
			ctx := context.WithValue(r.Context(), aiTaskAuthKey, &AITaskAuth{Task: task})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeAITaskAuthRequired(w http.ResponseWriter) {
	httperr.Write(w, http.StatusUnauthorized, "Invalid task token", "authentication_error", "invalid_task_token")
}
