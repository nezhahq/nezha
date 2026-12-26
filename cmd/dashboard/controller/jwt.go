package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/goccy/go-json"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/idcodec"
	"github.com/nezhahq/nezha/pkg/utils"
	"github.com/nezhahq/nezha/service/singleton"
)

const (
	jwtClaimUserID = "uid"
	jwtClaimKeyID  = "keyId"
	jwtKeyIDBytes  = 32
	// jwtLastUsedWriteInterval is how stale a session's last_used_at may get.
	jwtLastUsedWriteInterval = time.Minute
)

func uaHash(c *gin.Context) string {
	sum := sha256.Sum256([]byte(c.Request.UserAgent()))
	return hex.EncodeToString(sum[:])
}

func issueJWTSession(c *gin.Context, user *model.User, jwtTimeoutHours int) (map[string]interface{}, error) {
	keyID, err := utils.GenerateRandomString(jwtKeyIDBytes)
	if err != nil {
		return nil, err
	}
	// encodedUID is reversible Sqids obfuscation keyed by JWTSecretKey, NOT
	// a one-way hash. It exists to defeat enumeration on the wire, not to
	// keep the uid confidential — see L2 note in idcodec docs.
	encodedUID, err := idcodec.Encode(user.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	sess := model.JWTSession{
		KeyID:        keyID,
		UserID:       user.ID,
		IP:           c.GetString(model.CtxKeyRealIPStr),
		UAHash:       uaHash(c),
		TokenVersion: user.TokenVersion,
		ExpiresAt:    now.Add(time.Hour * time.Duration(jwtTimeoutHours)),
		CreatedAt:    now,
		LastUsedAt:   now,
	}
	if err := singleton.DB.Create(&sess).Error; err != nil {
		return nil, err
	}
	return map[string]interface{}{
		jwtClaimUserID: encodedUID,
		jwtClaimKeyID:  keyID,
	}, nil
}

func initParams() *jwt.GinJWTMiddleware {
	return &jwt.GinJWTMiddleware{
		Realm:      singleton.Conf.SiteName,
		Key:        []byte(singleton.Conf.JWTSecretKey),
		CookieName: sessionCookieName,
		// The cookie is written by setSessionCookie (per-request Secure,
		// HttpOnly); gin-jwt only supports a fixed Secure flag.
		SendCookie: false,
		// Pin the signing algorithm so a future library default change (or an
		// `alg: none` confusion attempt) cannot weaken token validation.
		SigningAlgorithm: "HS256",
		// Lax keeps OAuth callback redirects (top-level GET navigations from
		// the provider domain) working while blocking cross-site POST CSRF.
		CookieSameSite: http.SameSiteLaxMode,
		Timeout:        time.Hour * time.Duration(singleton.Conf.JWTTimeout),
		MaxRefresh:     time.Hour * time.Duration(singleton.Conf.JWTTimeout),
		IdentityKey:    model.CtxKeyAuthorizedUser,
		PayloadFunc:    payloadFunc(),

		IdentityHandler: identityHandler(),
		Authenticator:   authenticator(),
		Authorizator:    authorizator(),
		Unauthorized:    unauthorized(),
		// query: token still accepted because the WebSocket browser API
		// cannot set Authorization headers; removing it would break the
		// /ws/* routes until the frontend migrates to cookie auth.
		TokenLookup:   "header: Authorization, query: token, cookie: nz-jwt",
		TokenHeadName: "Bearer",
		TimeFunc:      time.Now,

		LoginResponse: func(c *gin.Context, code int, token string, expire time.Time) {
			setSessionCookie(c, token)
			setCSRFCookie(c)
			c.JSON(http.StatusOK, model.CommonResponse[model.LoginResponse]{
				Success: true,
				Data: model.LoginResponse{
					Token:  token,
					Expire: expire.Format(time.RFC3339),
				},
			})
		},
		RefreshResponse: refreshResponse,
	}
}

func payloadFunc() func(data any) jwt.MapClaims {
	return func(data any) jwt.MapClaims {
		if v, ok := data.(map[string]interface{}); ok {
			return v
		}
		return jwt.MapClaims{}
	}
}

func identityHandler() func(c *gin.Context) any {
	return func(c *gin.Context) any {
		// The dashboard sets nz-jwt once and host-only, so a request carries it
		// twice only when another host under the same parent domain (e.g. a
		// member NAT domain) planted a second one with Domain=<parent>. gin-jwt
		// reads the first, and a longer Path lists the planted one first, so
		// that host would choose the account this request runs as. Such a
		// request has no trustworthy session: authenticate nobody.
		if len(c.Request.CookiesNamed("nz-jwt")) > 1 {
			return nil
		}

		claims := jwt.ExtractClaims(c)

		keyID, ok := claims[jwtClaimKeyID].(string)
		if !ok || keyID == "" {
			return nil
		}
		encodedUID, ok := claims[jwtClaimUserID].(string)
		if !ok || encodedUID == "" {
			return nil
		}
		claimUID, err := idcodec.Decode(encodedUID)
		if err != nil {
			realIP := c.GetString(model.CtxKeyRealIPStr)
			model.BlockIP(singleton.DB, realIP, model.WAFBlockReasonTypeBruteForceToken, model.BlockIDToken)
			return nil
		}

		var sess model.JWTSession
		if err := singleton.DB.First(&sess, "key_id = ?", keyID).Error; err != nil {
			return nil
		}
		if sess.RevokedAt != nil {
			return nil
		}
		now := time.Now()
		if now.After(sess.ExpiresAt) {
			return nil
		}
		if claimUID != sess.UserID {
			realIP := c.GetString(model.CtxKeyRealIPStr)
			model.BlockIP(singleton.DB, realIP, model.WAFBlockReasonTypeBruteForceToken, model.BlockIDToken)
			return nil
		}
		currentIP := c.GetString(model.CtxKeyRealIPStr)
		if !singleton.Conf.JWTIPChangeAllowed() && sess.IP != currentIP {
			c.Set(model.CtxKeyIsIPMismatch, true)
			return nil
		}

		var user model.User
		if err := singleton.DB.First(&user, sess.UserID).Error; err != nil {
			return nil
		}
		if user.TokenVersion != sess.TokenVersion {
			return nil
		}

		// last_used_at is only shown to the user, so it is written at most
		// once per jwtLastUsedWriteInterval: a write on every request makes
		// each one wait for SQLite's write lock behind maintenance and agent
		// reports. Revocation, expiry and token_version are still read above
		// on every request. A last_used_at in the future (clock set back) is
		// rewritten at once.
		if since := now.Sub(sess.LastUsedAt); since < 0 || since >= jwtLastUsedWriteInterval {
			_ = singleton.DB.Model(&model.JWTSession{}).
				Where("key_id = ?", keyID).
				Update("last_used_at", now).Error
		}

		c.Set(jwtClaimKeyID, keyID)
		return &user
	}
}

// jwtSessionStillLive repeats on tx what identityHandler checked when the
// request arrived: the session belongs to the user, is neither revoked nor
// expired, and was issued for the user's current token_version. A handler
// that waits for a third party between authentication and a write calls it
// first in the transaction of that write, so that it does not act for a
// session that was revoked while it waited. The check is one conditional
// UPDATE, so the transaction starts as a writer and needs no SQLite
// read-to-write lock upgrade.
func jwtSessionStillLive(tx *gorm.DB, keyID string, userID uint64) bool {
	now := time.Now()
	live := tx.Model(&model.JWTSession{}).
		Where("key_id = ? AND user_id = ? AND revoked_at IS NULL AND expires_at > ?", keyID, userID, now).
		Where("token_version = (?)", tx.Model(&model.User{}).Select("token_version").Where("id = ?", userID)).
		Update("last_used_at", now)
	return live.Error == nil && live.RowsAffected == 1
}

// User Login
// @Summary user login
// @Schemes
// @Description user login
// @Accept json
// @param loginRequest body model.LoginRequest true "Login Request"
// @Produce json
// @Success 200 {object} model.CommonResponse[model.LoginResponse]
// @Router /login [post]
func authenticator() func(c *gin.Context) (any, error) {
	return func(c *gin.Context) (any, error) {
		var loginVals model.LoginRequest
		if c.GetHeader("Sec-Fetch-Site") == "cross-site" {
			return nil, jwt.ErrFailedAuthentication
		}
		if !checkSameOrigin(c.Request) {
			return nil, refuseLoginOriginMismatch(c)
		}
		if c.ContentType() != "application/json" {
			return nil, jwt.ErrMissingLoginValues
		}
		// Form-compatible login permits cross-site form submissions without a preflight.
		if err := c.ShouldBindJSON(&loginVals); err != nil {
			return "", jwt.ErrMissingLoginValues
		}

		if loginVals.Username == "" || loginVals.Password == "" {
			return nil, jwt.ErrFailedAuthentication
		}
		var user model.User
		realip := c.GetString(model.CtxKeyRealIPStr)

		if err := singleton.DB.Select("id", "password", "reject_password", "token_version").Where("username = ?", loginVals.Username).First(&user).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				model.BlockIP(singleton.DB, realip, model.WAFBlockReasonTypeLoginFail, model.BlockIDUnknownUser)
			}
			return nil, jwt.ErrFailedAuthentication
		}

		if user.RejectPassword {
			model.BlockIP(singleton.DB, realip, model.WAFBlockReasonTypeLoginFail, int64(user.ID))
			return nil, jwt.ErrFailedAuthentication
		}

		if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(loginVals.Password)); err != nil {
			model.BlockIP(singleton.DB, realip, model.WAFBlockReasonTypeLoginFail, int64(user.ID))
			return nil, jwt.ErrFailedAuthentication
		}

		model.UnblockIP(singleton.DB, realip, model.BlockIDUnknownUser)
		model.UnblockIP(singleton.DB, realip, int64(user.ID))

		return issueJWTSession(c, &user, singleton.Conf.JWTTimeout)
	}
}

func authorizator() func(data any, c *gin.Context) bool {
	return func(data any, c *gin.Context) bool {
		_, ok := data.(*model.User)
		return ok
	}
}

func unauthorized() func(c *gin.Context, code int, message string) {
	return func(c *gin.Context, code int, message string) {
		errMsg := "ApiErrorUnauthorized"
		if c.GetBool(ctxKeyLoginOriginMismatch) {
			errMsg = loginOriginMismatchMessage()
		}
		c.JSON(http.StatusOK, model.CommonResponse[any]{
			Success: false,
			Error:   errMsg,
		})
	}
}

// Refresh token
// @Summary Refresh token
// @Security BearerAuth
// @Schemes
// @Description Refresh token
// @Tags auth required
// @Produce json
// @Success 200 {object} model.CommonResponse[model.LoginResponse]
// @Router /refresh-token [post]
func refreshResponse(c *gin.Context, code int, token string, expire time.Time) {
	if keyID := c.GetString(jwtClaimKeyID); keyID != "" {
		_ = singleton.DB.Model(&model.JWTSession{}).
			Where("key_id = ?", keyID).
			Updates(map[string]interface{}{
				"expires_at":   expire,
				"last_used_at": time.Now(),
			}).Error
	}
	setSessionCookie(c, token)
	setCSRFCookie(c)
	c.JSON(http.StatusOK, model.CommonResponse[model.LoginResponse]{
		Success: true,
		Data: model.LoginResponse{
			Token:  token,
			Expire: expire.Format(time.RFC3339),
		},
	})
}

// Logout
// @Summary Logout
// @Security BearerAuth
// @Schemes
// @Description Revoke the current login session and expire its cookie
// @Tags auth required
// @Produce json
// @Success 200 {object} model.CommonResponse[any]
// @Router /logout [post]
//
// The frontend used to "log out" by deleting its cookies only. That ends
// nothing on the server: a token copied out of the browser (or sent in an
// Authorization header) stayed valid until expiry. Revoke the session row so
// identityHandler rejects it from now on. Only this session is revoked; the
// user's other devices stay signed in.
func logout(c *gin.Context) (any, error) {
	keyID, _ := jwt.ExtractClaims(c)[jwtClaimKeyID].(string)
	if keyID != "" {
		if err := singleton.RevokeJWTSession(keyID); err != nil {
			return nil, newGormError("%v", err)
		}
		streamConnections.revokeCredential(streamCredential{sessionID: keyID})
	}
	clearSessionCookie(c)
	return nil, nil
}

func fallbackAuthMiddleware(mw *jwt.GinJWTMiddleware) func(c *gin.Context) {
	return func(c *gin.Context) {
		claims, err := mw.GetClaimsFromJWT(c)
		if err != nil {
			return
		}

		switch v := claims["exp"].(type) {
		case nil:
			return
		case float64:
			if int64(v) < mw.TimeFunc().Unix() {
				return
			}
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return
			}
			if n < mw.TimeFunc().Unix() {
				return
			}
		default:
			return
		}

		realIP := c.GetString(model.CtxKeyRealIPStr)

		c.Set("JWT_PAYLOAD", claims)
		identity := mw.IdentityHandler(c)

		if identity != nil {
			model.UnblockIP(singleton.DB, realIP, model.BlockIDToken)
			c.Set(mw.IdentityKey, identity)
		}
		// Revoked or version-stale sessions are not evidence of an IP guessing attack.

		c.Next()
	}
}
