package kernel

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	webuiAuthCookieName = "omni_webui_auth"
	webuiAuthMaxAgeSec  = 30 * 24 * 60 * 60
	webuiAuthFailDelay  = 300 * time.Millisecond
)

type APIAuthStatus struct {
	Enabled       bool `json:"enabled"`
	Authenticated bool `json:"authenticated"`
}

func deriveWebUIAuthToken(secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("omni-bot-webui-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func constantTimeEqualString(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (rt *Runtime) isWebUIAuthEnabled() bool {
	return rt.webuiSecret != ""
}

func (rt *Runtime) isRequestAuthorized(r *http.Request) bool {
	if !rt.isWebUIAuthEnabled() {
		return true
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		if constantTimeEqualString(strings.TrimSpace(auth[7:]), rt.webuiSecret) {
			return true
		}
	}
	if headerSecret := strings.TrimSpace(r.Header.Get("X-WebUI-Secret")); headerSecret != "" {
		if constantTimeEqualString(headerSecret, rt.webuiSecret) {
			return true
		}
	}
	if cookie, err := r.Cookie(webuiAuthCookieName); err == nil {
		if constantTimeEqualString(strings.TrimSpace(cookie.Value), rt.webuiCookieToken) {
			return true
		}
	}
	return false
}

func requiresWebUIAuth(urlPath string) bool {
	if urlPath == "/ws" || strings.HasPrefix(urlPath, "/ws/") {
		return true
	}
	if urlPath == "/api" || strings.HasPrefix(urlPath, "/api/") {
		switch urlPath {
		case "/api/auth/status", "/api/auth/login", "/api/auth/logout":
			return false
		default:
			return true
		}
	}
	return false
}

func (rt *Runtime) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rt.isWebUIAuthEnabled() && requiresWebUIAuth(r.URL.Path) && !rt.isRequestAuthorized(r) {
			w.Header().Set("Cache-Control", "no-store")
			writeAPIError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (rt *Runtime) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeAPIJSON(w, http.StatusOK, APIAuthStatus{
		Enabled:       rt.isWebUIAuthEnabled(),
		Authenticated: rt.isRequestAuthorized(r),
	})
}

func (rt *Runtime) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !rt.isWebUIAuthEnabled() {
		writeAPIJSON(w, http.StatusOK, APIAuthStatus{
			Enabled:       false,
			Authenticated: true,
		})
		return
	}

	var body struct {
		Secret string `json:"secret"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !constantTimeEqualString(strings.TrimSpace(body.Secret), rt.webuiSecret) {
		if rt.authFailDelay > 0 {
			timer := time.NewTimer(rt.authFailDelay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		writeAPIError(w, http.StatusUnauthorized, "密钥错误")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     webuiAuthCookieName,
		Value:    rt.webuiCookieToken,
		Path:     "/",
		MaxAge:   webuiAuthMaxAgeSec,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	writeAPIJSON(w, http.StatusOK, APIAuthStatus{
		Enabled:       true,
		Authenticated: true,
	})
}

func (rt *Runtime) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name:     webuiAuthCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	writeAPIJSON(w, http.StatusOK, APIAuthStatus{
		Enabled:       rt.isWebUIAuthEnabled(),
		Authenticated: !rt.isWebUIAuthEnabled(),
	})
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}
