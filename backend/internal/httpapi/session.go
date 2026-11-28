package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"unicode/utf8"

	"fss/internal/auth"
	"fss/internal/config"
)

const maxAuthBody = 16 << 10

type session struct {
	SessionID string            `json:"sessionId"`
	Login     string            `json:"login"`
	Policy    config.FilePolicy `json:"filePolicy"`
}

func (api *API) getSession(w http.ResponseWriter, r *http.Request) {
	p, err := api.accounts.Authenticate(r.Context(), CookieToken(r))
	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		w.WriteHeader(http.StatusNoContent)
	case err != nil:
		api.writeAuthError(w, r, err)
	default:
		WriteJSON(w, http.StatusOK, session{p.SessionID, p.Login, api.policy})
	}
}

func invalidBody(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusBadRequest, "invalid_request", "Некорректное тело запроса")
}

func (api *API) readAuthBody(w http.ResponseWriter, r *http.Request, fields map[string]any) bool {
	contentType, _, err := mime.ParseMediaType(header(r, "Content-Type"))
	if err != nil || contentType != "application/json" {
		WriteError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "Ожидается application/json")
		return false
	}

	limitBytes := max(maxAuthBody, 1024+12*api.authLimits.Password.MaxCharacters+224*config.MaxSessionIDs)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(limitBytes)))
	if IsBodyTooLarge(err) {
		WriteError(w, r, http.StatusRequestEntityTooLarge, "limit_exceeded", "Тело запроса слишком велико")
		return false
	}
	if err != nil || !utf8.Valid(body) ||
		!validSurrogatePairs(body) || !decodeAuthObject(body, fields) {
		invalidBody(w, r)
		return false
	}
	return true
}

func decodeAuthObject(body []byte, fields map[string]any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return false
		}
		key, ok := name.(string)
		if !ok || fields[key] == nil || decoder.Decode(fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}

	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return false
	}
	_, err = decoder.Token()
	return errors.Is(err, io.EOF)
}

func validSurrogatePairs(body []byte) bool {
	for i := 0; i+5 < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		i++
		if body[i] != 'u' {
			continue
		}
		code, err := strconv.ParseUint(string(body[i+1:i+5]), 16, 16)
		if err != nil || code < 0xd800 || code > 0xdfff {
			continue
		}
		i += 5
		if code >= 0xdc00 || i+5 >= len(body) || !bytes.Equal(body[i:i+2], []byte(`\u`)) {
			return false
		}
		low, err := strconv.ParseUint(string(body[i+2:i+6]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 5
	}
	return true
}

func (api *API) login(w http.ResponseWriter, r *http.Request) {
	var inputLogin, secret string
	if !api.readAuthBody(w, r, map[string]any{"login": &inputLogin, "password": &secret}) {
		return
	}
	login, ok := auth.CanonicalLogin(inputLogin)
	if !ok || !auth.ValidPassword(secret, api.authLimits.Password) {
		invalidBody(w, r)
		return
	}
	ip, ok := sourceIP(w, r)
	if !ok {
		return
	}

	p, token, err := api.accounts.Login(
		r.Context(), login, secret, CookieToken(r), ip, RequestID(r.Context()),
	)
	if err != nil {
		api.writeAuthError(w, r, err)
		return
	}
	api.setCookie(w, token)
	WriteJSON(w, http.StatusOK, session{p.SessionID, p.Login, api.policy})
}

func (api *API) logout(w http.ResponseWriter, r *http.Request) {
	p, ok := api.RequireSession(w, r, true)
	if !ok {
		return
	}
	if err := api.accounts.Logout(r.Context(), p, RequestID(r.Context())); err != nil {
		api.writeAuthError(w, r, err)
		return
	}
	api.setCookie(w, "")
	w.WriteHeader(http.StatusNoContent)
}

func (api *API) querySessions(w http.ResponseWriter, r *http.Request) {
	p, ok := api.RequireSession(w, r, true)
	if !ok {
		return
	}

	var secret string
	if !api.readAuthBody(w, r, map[string]any{"password": &secret}) {
		return
	}
	if !auth.ValidPassword(secret, api.authLimits.Password) {
		invalidBody(w, r)
		return
	}
	ip, ok := sourceIP(w, r)
	if !ok {
		return
	}

	sessions, err := api.accounts.QuerySessions(r.Context(), p, secret, ip)
	if err != nil {
		api.writeAuthError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, sessions)
}

func (api *API) revokeSessions(w http.ResponseWriter, r *http.Request) {
	p, ok := api.RequireSession(w, r, true)
	if !ok {
		return
	}

	var secret, scope string
	var ids []string
	fields := map[string]any{
		"password":   &secret,
		"scope":      &scope,
		"sessionIds": &ids,
	}
	if !api.readAuthBody(w, r, fields) {
		return
	}
	_, omittedIDs := fields["sessionIds"]
	if !auth.ValidPassword(secret, api.authLimits.Password) || !isValidRevokeScope(scope, omittedIDs, ids) {
		invalidBody(w, r)
		return
	}
	ip, ok := sourceIP(w, r)
	if !ok {
		return
	}

	result, err := api.accounts.RevokeSessions(
		r.Context(), p, secret, ip, RequestID(r.Context()), ids,
	)
	if err != nil {
		api.writeAuthError(w, r, err)
		return
	}
	if result.CurrentSessionRevoked {
		api.setCookie(w, "")
	}
	WriteJSON(w, http.StatusOK, result)
}

func isValidRevokeScope(scope string, omittedIDs bool, ids []string) bool {
	if scope == "all" {
		return omittedIDs
	}
	if scope != "selected" || len(ids) < 1 || len(ids) > config.MaxSessionIDs {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !auth.ValidSessionID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
