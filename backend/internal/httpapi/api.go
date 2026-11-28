package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"fss/internal/auth"
	"fss/internal/config"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgconn"
)

const cookieName = "__Host-fss_session"

type requestIDKey struct{}

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type API struct {
	accounts   *auth.Service
	logger     *slog.Logger
	origin     string
	policy     config.FilePolicy
	authLimits config.AuthLimits
}

func New(
	accounts *auth.Service, logger *slog.Logger, origin string, policy config.FilePolicy,
	registerFiles func(chi.Router),
) http.Handler {
	authLimits := config.DefaultAuthLimits()
	if accounts != nil {
		authLimits = accounts.Limits()
	}
	api := &API{
		accounts:   accounts,
		logger:     logger,
		origin:     origin,
		policy:     policy,
		authLimits: authLimits,
	}

	router := chi.NewRouter()
	router.Use(api.middleware)
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, http.StatusNotFound, "not_found", "Маршрут не найден")
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		var methods []string
		for _, method := range []string{
			http.MethodConnect, http.MethodDelete, http.MethodGet, http.MethodHead,
			http.MethodOptions, http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodTrace,
		} {
			if router.Match(chi.NewRouteContext(), method, path) {
				methods = append(methods, method)
			}
		}
		if len(methods) != 0 {
			w.Header().Set("Allow", strings.Join(methods, ", "))
		}
		WriteError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "Метод не поддерживается")
	})

	router.Group(func(routes chi.Router) {
		routes.Use(api.shortRequest)
		routes.Get("/api/session", api.getSession)
		routes.Post("/api/session", api.login)
		routes.Delete("/api/session", api.logout)
		routes.Post("/api/sessions/query", api.querySessions)
		routes.Delete("/api/sessions", api.revokeSessions)
	})
	if registerFiles != nil {
		registerFiles(router)
	}
	return router
}

func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func NewRequestID() string {
	var bytes [16]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

func header(r *http.Request, name string) string {
	values := r.Header.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func withResponseMetadata(w http.ResponseWriter, r *http.Request) *http.Request {
	id := header(r, "X-Request-ID")
	if !requestIDPattern.MatchString(id) {
		id = NewRequestID()
	}
	w.Header().Set("X-Request-ID", id)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	return r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
}

func (api *API) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		r = withResponseMetadata(w, r)
		id := RequestID(r.Context())
		wrapped := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

		defer func() {
			if cause := recover(); cause != nil {
				if cause == http.ErrAbortHandler {
					panic(cause)
				}
				api.logger.Error("request handler panicked",
					"request_id", id,
					"method", r.Method,
					"route", chi.RouteContext(r.Context()).RoutePattern(),
					"panic_type", fmt.Sprintf("%T", cause),
					"stack", panicFrames(),
				)
				if wrapped.Status() != 0 {
					panic(http.ErrAbortHandler)
				}
				WriteError(wrapped, r, http.StatusInternalServerError, "internal_error", "Ошибка сервиса")
			}
			api.logger.Info("http request",
				"request_id", id,
				"method", r.Method,
				"route", chi.RouteContext(r.Context()).RoutePattern(),
				"status", wrapped.Status(),
				"duration_ms", time.Since(start).Milliseconds(),
			)
		}()

		if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
			timeout := api.policy.RequestTimeout()
			if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/uploads/") {
				timeout = api.policy.UploadTimeout()
			}
			ctx, cancel := context.WithDeadline(r.Context(), start.Add(timeout))
			defer cancel()
			r = r.WithContext(ctx)
			deadline, _ := ctx.Deadline()
			if err := http.NewResponseController(wrapped).SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
				WriteUnavailable(wrapped, r)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/") &&
			(r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete) &&
			(header(r, "Origin") != api.origin || header(r, "X-FSS-CSRF") != "1") {
			WriteError(wrapped, r, http.StatusForbidden, "csrf_rejected", "Источник запроса отклонён")
			return
		}
		next.ServeHTTP(wrapped, r)
	})
}

func panicFrames() []string {
	// Keep code locations only. Panic values and stack arguments may contain secrets.
	var pcs [24]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	stack := make([]string, 0, n)
	for {
		frame, more := frames.Next()
		stack = append(stack, fmt.Sprintf("%s:%d", frame.Function, frame.Line))
		if !more {
			return stack
		}
	}
}

func (api *API) shortRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), api.policy.RequestTimeout())
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func CookieToken(r *http.Request) string {
	cookies := r.CookiesNamed(cookieName)
	if len(cookies) != 1 {
		return ""
	}
	return cookies[0].Value
}

func (api *API) setCookie(w http.ResponseWriter, token string) {
	cookie := &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(api.authLimits.SessionLifetime / time.Second),
	}
	if token == "" {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}
	http.SetCookie(w, cookie)
}

func (api *API) RequireSession(w http.ResponseWriter, r *http.Request, bind bool) (auth.Principal, bool) {
	p, err := api.accounts.Authenticate(r.Context(), CookieToken(r))
	if err != nil {
		api.writeAuthError(w, r, err)
		return auth.Principal{}, false
	}
	if bind && !RequireMatchingSession(w, r, p) {
		return auth.Principal{}, false
	}
	return p, true
}

func RequireMatchingSession(w http.ResponseWriter, r *http.Request, p auth.Principal) bool {
	id := header(r, "X-FSS-Session")
	if !auth.ValidSessionID(id) {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "Некорректный идентификатор сессии")
		return false
	}
	if id != p.SessionID {
		WriteError(w, r, http.StatusConflict, "session_changed", "Текущая сессия изменилась")
		return false
	}
	return true
}

func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func IsBodyTooLarge(err error) bool {
	_, ok := errors.AsType[*http.MaxBytesError](err)
	return ok
}

func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if r.ProtoMajor == 1 && r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
	var retryAfter int
	if status == http.StatusTooManyRequests {
		if seconds, err := strconv.Atoi(w.Header().Get("Retry-After")); err == nil && seconds > 0 {
			retryAfter = seconds
		}
	}
	WriteJSON(w, status, struct {
		Code              string `json:"code"`
		Message           string `json:"message"`
		RequestID         string `json:"requestId"`
		RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	}{
		Code:              code,
		Message:           message,
		RequestID:         RequestID(r.Context()),
		RetryAfterSeconds: retryAfter,
	})
}

func WriteUnavailable(w http.ResponseWriter, r *http.Request) {
	if RequestID(r.Context()) == "" {
		r = withResponseMetadata(w, r)
	}
	WriteError(w, r, http.StatusServiceUnavailable, "service_unavailable", "Сервис временно недоступен")
}

func (api *API) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	var limited auth.RateLimited
	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		WriteError(w, r, http.StatusUnauthorized, "authentication_required", "Требуется вход")
	case errors.Is(err, auth.ErrInvalidLogin):
		WriteError(w, r, http.StatusUnauthorized, "invalid_credentials", "Неверный логин или пароль")
	case errors.Is(err, auth.ErrReauthentication):
		WriteError(w, r, http.StatusUnauthorized, "reauthentication_failed", "Неверный текущий пароль")
	case errors.As(err, &limited):
		w.Header().Set("Retry-After", strconv.Itoa(limited.RetryAfter))
		WriteError(w, r, http.StatusTooManyRequests, "rate_limited", "Слишком много попыток, повторите позже")
	case errors.Is(err, auth.ErrOutcomeUnknown):
		api.logger.Warn("auth transaction outcome unknown", "request_id", RequestID(r.Context()))
		WriteError(w, r, http.StatusServiceUnavailable, "operation_outcome_unknown", "Результат операции не подтверждён")
	default:
		if database, ok := errors.AsType[*pgconn.PgError](err); ok {
			api.logger.Error("auth database error",
				"request_id", RequestID(r.Context()),
				"sql_state", database.Code,
			)
			if !strings.HasPrefix(database.Code, "08") && !strings.HasPrefix(database.Code, "57") {
				WriteError(w, r, http.StatusInternalServerError, "internal_error", "Ошибка сервиса")
				return
			}
		} else {
			_, connectionError := errors.AsType[net.Error](err)
			api.logger.Error("auth operation failed",
				"request_id", RequestID(r.Context()),
				"connection_error", connectionError,
			)
		}
		WriteUnavailable(w, r)
	}
}

func sourceIP(w http.ResponseWriter, r *http.Request) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(header(r, "X-FSS-Client-IP"))
	if err != nil || addr.Zone() != "" {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "Некорректный источник запроса")
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
