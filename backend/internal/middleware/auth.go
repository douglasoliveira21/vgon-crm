package middleware

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/evocrm/backend/internal/config"
	"github.com/gofiber/fiber/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type Claims struct {
	UserID    string `json:"user_id"`
	CompanyID string `json:"company_id"`
	RoleSlug  string `json:"role_slug"`
	Email     string `json:"email"`
	SessionID string `json:"session_id"`
	jwt.RegisteredClaims
}

func AuthMiddleware(db *sql.DB, cfg *config.Config) fiber.Handler {
	return func(c *fiber.Ctx) error {
		tokenString := c.Cookies("crm_access")
		authHeader := c.Get("Authorization")
		if tokenString == "" && authHeader != "" {
			tokenString = strings.TrimPrefix(authHeader, "Bearer ")
			if tokenString == authHeader {
				tokenString = ""
			}
		}
		if tokenString == "" {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Authentication required"})
		}

		claims := &Claims{}
		token, err := jwt.ParseWithClaims(tokenString, claims, func(token *jwt.Token) (interface{}, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return []byte(cfg.JWTSecret), nil
		})
		if err != nil || !token.Valid || claims.SessionID == "" {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Invalid or expired session"})
		}

		var active bool
		err = db.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM refresh_tokens
			WHERE session_id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > NOW()
		)`, claims.SessionID, claims.UserID).Scan(&active)
		if err != nil || !active {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Session revoked or expired"})
		}

		c.Locals("user_id", claims.UserID)
		c.Locals("company_id", claims.CompanyID)
		c.Locals("role_slug", claims.RoleSlug)
		c.Locals("email", claims.Email)
		c.Locals("session_id", claims.SessionID)
		return c.Next()
	}
}

// GenerateTokens creates access and refresh tokens
func GenerateTokens(userID, companyID, roleSlug, email string, cfg *config.Config) (string, string, error) {
	return GenerateTokensForSession(userID, companyID, roleSlug, email, uuid.New().String(), cfg)
}

func GenerateTokensForSession(userID, companyID, roleSlug, email, sessionID string, cfg *config.Config) (string, string, error) {
	// Access token
	claims := &Claims{
		UserID:    userID,
		CompanyID: companyID,
		RoleSlug:  roleSlug,
		Email:     email,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(cfg.JWTExpiration)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}

	accessToken := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	accessTokenString, err := accessToken.SignedString([]byte(cfg.JWTSecret))
	if err != nil {
		return "", "", err
	}

	// Refresh token
	refreshClaims := &Claims{
		UserID:    userID,
		CompanyID: companyID,
		RoleSlug:  roleSlug,
		Email:     email,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(cfg.JWTRefreshExpiry)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}

	refreshToken := jwt.NewWithClaims(jwt.SigningMethodHS256, refreshClaims)
	refreshTokenString, err := refreshToken.SignedString([]byte(cfg.JWTRefreshSecret))
	if err != nil {
		return "", "", err
	}

	return accessTokenString, refreshTokenString, nil
}

// SuperAdminMiddleware checks if the authenticated user has is_super_admin = true
func SuperAdminMiddleware(db *sql.DB) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)

		var isSuperAdmin bool
		err := db.QueryRow("SELECT COALESCE(is_super_admin, false) FROM users WHERE id = $1", userID).Scan(&isSuperAdmin)
		if err != nil {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
				"error": "Access denied",
			})
		}

		if !isSuperAdmin {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
				"error": "Super admin access required",
			})
		}

		return c.Next()
	}
}

// ActiveTenantMiddleware blocks active access tokens after a tenant or user is suspended.
func ActiveTenantMiddleware(db *sql.DB) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID, _ := c.Locals("user_id").(string)
		companyID, _ := c.Locals("company_id").(string)
		var allowed bool
		err := db.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM users u
				JOIN companies co ON co.id = u.company_id
				WHERE u.id = $1 AND u.company_id = $2 AND u.is_active = true AND co.is_active = true
			)
		`, userID, companyID).Scan(&allowed)
		if err != nil || !allowed {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Tenant ou usuário suspenso"})
		}
		return c.Next()
	}
}

// RBACMiddleware checks if user has required permission
func RBACMiddleware(requiredPermissions ...string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		roleSlug, _ := c.Locals("role_slug").(string)
		for _, permission := range requiredPermissions {
			if !RoleHasPermission(roleSlug, permission) {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
					"error":      "Você não tem permissão para acessar este recurso",
					"permission": permission,
				})
			}
		}
		return c.Next()
	}
}

// RequireAnyPermission lets through roles holding at least one of the
// permissions, for data shared by features with different audiences.
func RequireAnyPermission(permissions ...string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		roleSlug, _ := c.Locals("role_slug").(string)
		for _, permission := range permissions {
			if RoleHasPermission(roleSlug, permission) {
				return c.Next()
			}
		}
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Você não tem permissão para acessar este recurso"})
	}
}

// DenyRoles blocks authenticated users whose role is explicitly denied.
func DenyRoles(deniedRoles ...string) fiber.Handler {
	denied := make(map[string]struct{}, len(deniedRoles))
	for _, role := range deniedRoles {
		denied[role] = struct{}{}
	}
	return func(c *fiber.Ctx) error {
		roleSlug, _ := c.Locals("role_slug").(string)
		if _, blocked := denied[roleSlug]; blocked {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Você não tem permissão para acessar este recurso"})
		}
		return c.Next()
	}
}

// CSRFMiddleware rejects state-changing cross-site browser requests. Public
// webhooks and the embedded widget use their own authentication contracts.
func CSRFMiddleware(frontendURL string) fiber.Handler {
	allowedOrigin := strings.TrimRight(frontendURL, "/")
	return func(c *fiber.Ctx) error {
		if c.Method() == fiber.MethodGet || c.Method() == fiber.MethodHead ||
			c.Method() == fiber.MethodOptions {
			return c.Next()
		}
		path := c.Path()
		if strings.HasPrefix(path, "/api/webhooks/") ||
			strings.HasPrefix(path, "/api/widget/") ||
			path == "/api/marketing/unsubscribe" { // signed link, opened outside the CRM
			return c.Next()
		}
		if strings.EqualFold(c.Get("Sec-Fetch-Site"), "cross-site") {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Cross-site request blocked"})
		}
		origin := strings.TrimRight(c.Get("Origin"), "/")
		if origin != "" && origin != allowedOrigin {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Invalid request origin"})
		}
		return c.Next()
	}
}

// RestrictedConversations tells whether a role sees only part of the company's
// conversations.
func RestrictedConversations(roleSlug string) bool {
	return roleSlug == "agent" || roleSlug == "supervisor" || roleSlug == "sales"
}

// ConversationVisibilitySQL is the one rule for what a restricted role may see,
// as a condition on the conversations table called alias; the user id is the
// parameter $argIdx. A supervisor sees the supervised teams plus what is
// assigned to them; the others see their own and the queues they belong to.
func ConversationVisibilitySQL(roleSlug, alias string, argIdx int) string {
	if roleSlug == "supervisor" {
		return fmt.Sprintf(`(
			%[1]s.assigned_to = $%[2]d
			OR EXISTS (
				SELECT 1 FROM team_users visible_tu
				WHERE visible_tu.team_id = %[1]s.team_id AND visible_tu.user_id = $%[2]d AND COALESCE(visible_tu.is_supervisor, false) = true
			)
		)`, alias, argIdx)
	}
	return fmt.Sprintf(`(
		%[1]s.assigned_to = $%[2]d
		OR (%[1]s.assigned_to IS NULL AND %[1]s.team_id IS NOT NULL AND EXISTS (
			SELECT 1 FROM team_users visible_tu WHERE visible_tu.team_id = %[1]s.team_id AND visible_tu.user_id = $%[2]d
		))
		OR (%[1]s.assigned_to IS NULL AND %[1]s.team_id IS NULL)
	)`, alias, argIdx)
}

func conversationAllowed(db *sql.DB, conversationID, companyID, userID, roleSlug string) (bool, error) {
	query := `SELECT EXISTS (SELECT 1 FROM conversations conv WHERE conv.id = $1 AND conv.company_id = $2`
	args := []interface{}{conversationID, companyID}
	if RestrictedConversations(roleSlug) {
		query += " AND " + ConversationVisibilitySQL(roleSlug, "conv", 3)
		args = append(args, userID)
	}
	var allowed bool
	err := db.QueryRow(query+")", args...).Scan(&allowed)
	return allowed, err
}

// CheckConversationAccess decides with the current data, without the cache
// CanAccessConversation uses for realtime delivery.
func CheckConversationAccess(db *sql.DB, conversationID, companyID, userID, roleSlug string) bool {
	allowed, err := conversationAllowed(db, conversationID, companyID, userID, roleSlug)
	return err == nil && allowed
}

// ConversationAccess limits restricted roles to their allowed conversations.
func ConversationAccess(db *sql.DB) fiber.Handler {
	return func(c *fiber.Ctx) error {
		roleSlug, _ := c.Locals("role_slug").(string)
		if !RestrictedConversations(roleSlug) {
			return c.Next()
		}
		companyID, _ := c.Locals("company_id").(string)
		userID, _ := c.Locals("user_id").(string)
		allowed, err := conversationAllowed(db, c.Params("id"), companyID, userID, roleSlug)
		if err != nil || !allowed {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Você não tem acesso a esta conversa"})
		}
		return c.Next()
	}
}

// conversationAccessTTL bounds how long an authorization decision is reused.
//
// The WebSocket hub calls CanAccessConversation once per connected client for
// every broadcast, from its single goroutine while holding a lock. With a few
// dozen agents online that was hundreds of serial queries per inbound
// message, so realtime delivery stalled for the whole tenant. Access changes
// (a transfer, a team change) take effect within this window instead of
// instantly, which is a fair trade for a chat sidebar.
const conversationAccessTTL = 5 * time.Second

type conversationAccessEntry struct {
	allowed   bool
	expiresAt time.Time
}

var (
	conversationAccessMu    sync.Mutex
	conversationAccessCache = map[string]conversationAccessEntry{}
)

func conversationAccessCached(key string) (bool, bool) {
	conversationAccessMu.Lock()
	defer conversationAccessMu.Unlock()
	entry, ok := conversationAccessCache[key]
	if !ok || time.Now().After(entry.expiresAt) {
		return false, false
	}
	return entry.allowed, true
}

func cacheConversationAccess(key string, allowed bool) {
	conversationAccessMu.Lock()
	defer conversationAccessMu.Unlock()
	// Entries expire in seconds, so dropping the whole map when it grows is
	// enough to bound memory without per-entry eviction bookkeeping.
	if len(conversationAccessCache) > 10000 {
		conversationAccessCache = map[string]conversationAccessEntry{}
	}
	conversationAccessCache[key] = conversationAccessEntry{
		allowed:   allowed,
		expiresAt: time.Now().Add(conversationAccessTTL),
	}
}

func CanAccessConversation(db *sql.DB, conversationID, companyID, userID, roleSlug string) bool {
	if conversationID == "" || companyID == "" || userID == "" {
		return false
	}

	cacheKey := conversationID + "|" + companyID + "|" + userID + "|" + roleSlug
	if allowed, ok := conversationAccessCached(cacheKey); ok {
		return allowed
	}

	// A failure here denies access, which silently drops the message for
	// that client, so make it visible instead of guessing — and don't
	// cache it, so a transient error doesn't stick for the whole TTL.
	allowed, err := conversationAllowed(db, conversationID, companyID, userID, roleSlug)
	if err != nil {
		log.Printf("[ACCESS] conversation check failed for %s/%s: %v", conversationID, userID, err)
		return false
	}
	cacheConversationAccess(cacheKey, allowed)
	return allowed
}

// SupervisorTeamAccess allows supervisors to add members only to teams they supervise.
func SupervisorTeamAccess(db *sql.DB) fiber.Handler {
	return func(c *fiber.Ctx) error {
		roleSlug, _ := c.Locals("role_slug").(string)
		if roleSlug != "supervisor" {
			return c.Next()
		}
		userID, _ := c.Locals("user_id").(string)
		companyID, _ := c.Locals("company_id").(string)
		teamID := c.Params("id")
		var allowed bool
		_ = db.QueryRow(`SELECT EXISTS (SELECT 1 FROM team_users tu JOIN teams t ON t.id = tu.team_id WHERE tu.team_id = $1 AND tu.user_id = $2 AND t.company_id = $3 AND COALESCE(tu.is_supervisor, false) = true)`, teamID, userID, companyID).Scan(&allowed)
		if !allowed {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Você não supervisiona este time"})
		}
		return c.Next()
	}
}

// RateLimiter creates a rate limiting middleware using Redis
func RateLimiter(rdb *redis.Client, maxRequests int, window time.Duration) fiber.Handler {
	return func(c *fiber.Ctx) error {
		path := c.Path()
		if c.Method() == fiber.MethodOptions ||
			path == "/ws" ||
			strings.HasPrefix(path, "/api/webhooks/") {
			return c.Next()
		}

		// Resolved by the ClientIP middleware, which ignores forwarding headers
		// the visitor could have made up to get a fresh bucket per request.
		ip := c.IP()

		// Stricter rate limit for auth endpoints (brute-force protection)
		limit := maxRequests
		dur := window
		if strings.HasPrefix(path, "/api/auth/login") || strings.HasPrefix(path, "/api/auth/register") {
			limit = 10
			dur = time.Minute
		} else if strings.HasPrefix(path, "/api/auth/forgot-password") || strings.HasPrefix(path, "/api/auth/reset-password") {
			limit = 5
			dur = time.Minute
		} else if strings.HasPrefix(path, "/api/auth/") {
			// Session renewal: a whole office can share one address.
			limit = 120
			dur = time.Minute
		}

		key := fmt.Sprintf("rate_limit:%s:%s:%s", ip, c.Method(), path)

		ctx := context.Background()
		count, err := rdb.Incr(ctx, key).Result()
		if err != nil {
			return c.Next()
		}

		if count == 1 {
			rdb.Expire(ctx, key, dur)
		}

		if count > int64(limit) {
			c.Set("Retry-After", fmt.Sprintf("%.0f", dur.Seconds()))
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error": "Muitas tentativas em pouco tempo. Aguarde um minuto e tente de novo.",
			})
		}

		return c.Next()
	}
}
