package handlers

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/evocrm/backend/internal/services"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func AuthLogin(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var req services.LoginRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}

		if req.Email == "" || req.Password == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o e-mail e a senha"})
		}

		// Verified before touching credentials so a bot can't probe passwords
		// without solving the challenge.
		if captchaEnabled(svc) {
			if err := services.VerifyTurnstile(svc.Config.TurnstileSecretKey, req.CaptchaToken, clientIP(c)); err != nil {
				recordLoginEvent(svc, c, req.Email, false, "captcha: "+err.Error(), "", "")
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": "Verificação de segurança falhou. Tente novamente.",
					"code":  "captcha_failed",
				})
			}
		}

		resp, err := svc.Auth.Login(&req)
		if err != nil {
			if errors.Is(err, services.ErrTwoFactorRequired) {
				return c.Status(fiber.StatusPreconditionRequired).JSON(fiber.Map{
					"error": "Informe o código do aplicativo autenticador",
					"code":  "two_factor_required",
				})
			}
			if errors.Is(err, services.ErrInvalidTwoFactorCode) {
				recordLoginEvent(svc, c, req.Email, false, err.Error(), "", "")
				return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
					"error": "Código de autenticação inválido",
					"code":  "invalid_two_factor_code",
				})
			}
			recordLoginEvent(svc, c, req.Email, false, err.Error(), "", "")
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": err.Error()})
		}
		recordLoginEvent(svc, c, req.Email, true, "", resp.User.ID, resp.User.CompanyID)
		_, _ = svc.DB.Exec(`
			UPDATE refresh_tokens SET ip_address = $1, user_agent = $2, last_used_at = NOW()
			WHERE id = (
				SELECT id FROM refresh_tokens WHERE user_id = $3 ORDER BY created_at DESC LIMIT 1
			)
		`, c.IP(), c.Get("User-Agent"), resp.User.ID)

		setAuthCookies(c, svc, resp.AccessToken, resp.RefreshToken)
		return c.JSON(resp)
	}
}

func captchaEnabled(svc *services.Container) bool {
	return svc.Config.TurnstileSiteKey != "" && svc.Config.TurnstileSecretKey != ""
}

func clientIP(c *fiber.Ctx) string {
	return c.IP()
}

// AuthCaptchaConfig tells the login page whether to render a CAPTCHA widget
// and with which public site key, so the frontend needs no build-time config.
func AuthCaptchaConfig(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if !captchaEnabled(svc) {
			return c.JSON(fiber.Map{"provider": "", "site_key": ""})
		}
		return c.JSON(fiber.Map{"provider": "turnstile", "site_key": svc.Config.TurnstileSiteKey})
	}
}

func BeginTwoFactorSetup(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)
		email := c.Locals("email").(string)
		secret, err := svc.Auth.BeginTwoFactorSetup(userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível iniciar o 2FA"})
		}
		return c.JSON(fiber.Map{
			"secret": secret,
			"otpauth_url": fmt.Sprintf("otpauth://totp/VGON:%s?secret=%s&issuer=VGON&digits=6&period=30",
				email, secret),
		})
	}
}

func ConfirmTwoFactor(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			Code string `json:"code"`
		}
		if c.BodyParser(&body) != nil || body.Code == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o código"})
		}
		if err := svc.Auth.ConfirmTwoFactor(c.Locals("user_id").(string), c.Locals("company_id").(string), body.Code); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Código inválido"})
		}
		_, _ = svc.DB.Exec(`
			UPDATE refresh_tokens SET revoked_at = NOW()
			WHERE user_id = $1 AND session_id <> $2 AND revoked_at IS NULL
		`, c.Locals("user_id"), c.Locals("session_id"))
		return c.JSON(fiber.Map{"message": "Autenticação em dois fatores ativada"})
	}
}

func DisableTwoFactor(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			Password string `json:"password"`
			Code     string `json:"code"`
		}
		if c.BodyParser(&body) != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		if err := svc.Auth.DisableTwoFactor(c.Locals("user_id").(string), c.Locals("company_id").(string), body.Password, body.Code); err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(fiber.Map{"message": "Autenticação em dois fatores desativada"})
	}
}

func recordLoginEvent(svc *services.Container, c *fiber.Ctx, email string, success bool, reason, userID, companyID string) {
	if userID == "" {
		_ = svc.DB.QueryRow(`
			SELECT COALESCE(id::text, ''), COALESCE(company_id::text, '')
			FROM users WHERE LOWER(email) = LOWER($1) ORDER BY created_at DESC LIMIT 1
		`, email).Scan(&userID, &companyID)
	}
	_, _ = svc.DB.Exec(`
		INSERT INTO login_events (id, company_id, user_id, email, success, failure_reason, ip_address, user_agent)
		VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, LOWER($4), $5, NULLIF($6, ''), $7, $8)
	`, uuid.New().String(), companyID, userID, email, success, reason, c.IP(), c.Get("User-Agent"))
}

func AuthRegister(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var req services.RegisterRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}

		if req.Email == "" || req.Password == "" || req.Name == "" || req.CompanyName == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Preencha todos os campos"})
		}

		if len(req.Password) < 8 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "A senha precisa ter pelo menos 8 caracteres"})
		}

		// Signup creates a whole tenant whose owner is an admin, so leaving
		// it unguarded let anyone script unlimited companies into the system.
		if !svc.Config.AllowPublicRegistration {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "Cadastro público desabilitado. Fale com o suporte para criar sua conta."})
		}
		if captchaEnabled(svc) {
			if err := services.VerifyTurnstile(svc.Config.TurnstileSecretKey, req.CaptchaToken, clientIP(c)); err != nil {
				log.Printf("[AUTH] Registration captcha failed for %s from %s: %v", req.Email, clientIP(c), err)
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
					"error": "Verificação de segurança falhou. Tente novamente.",
					"code":  "captcha_failed",
				})
			}
		}

		resp, err := svc.Auth.Register(&req)
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}

		setAuthCookies(c, svc, resp.AccessToken, resp.RefreshToken)
		return c.Status(fiber.StatusCreated).JSON(resp)
	}
}

func AuthRefresh(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = c.BodyParser(&body)
		if c.Cookies(supportSessionCookie) != "" {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "O acesso de suporte expirou. Entre novamente."})
		}
		if body.RefreshToken == "" {
			body.RefreshToken = c.Cookies("crm_refresh")
		}
		if body.RefreshToken == "" {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Sessão expirada. Entre novamente."})
		}

		resp, err := svc.Auth.RefreshToken(body.RefreshToken)
		if err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": err.Error()})
		}

		setAuthCookies(c, svc, resp.AccessToken, resp.RefreshToken)
		return c.JSON(resp)
	}
}

// supportSessionCookie is present while an administrator is inside a tenant.
const supportSessionCookie = "crm_support"

func clearSupportCookie(c *fiber.Ctx, secure bool) {
	c.Cookie(&fiber.Cookie{Name: supportSessionCookie, Path: "/api/auth", HTTPOnly: true,
		Secure: secure, SameSite: fiber.CookieSameSiteLaxMode, MaxAge: -1})
}

func setAuthCookies(c *fiber.Ctx, svc *services.Container, accessToken, refreshToken string) {
	secure := strings.EqualFold(svc.Config.AppEnv, "production")
	clearSupportCookie(c, secure)
	c.Cookie(&fiber.Cookie{
		Name: "crm_access", Value: accessToken, Path: "/", HTTPOnly: true,
		Secure: secure, SameSite: fiber.CookieSameSiteLaxMode,
		MaxAge: int(svc.Config.JWTExpiration.Seconds()),
	})
	c.Cookie(&fiber.Cookie{
		Name: "crm_refresh", Value: refreshToken, Path: "/api/auth", HTTPOnly: true,
		Secure: secure, SameSite: fiber.CookieSameSiteLaxMode,
		MaxAge: int(svc.Config.JWTRefreshExpiry.Seconds()),
	})
}

func clearAuthCookies(c *fiber.Ctx, svc *services.Container) {
	secure := strings.EqualFold(svc.Config.AppEnv, "production")
	clearSupportCookie(c, secure)
	for _, cookie := range []fiber.Cookie{
		{Name: "crm_access", Path: "/", HTTPOnly: true, Secure: secure, SameSite: fiber.CookieSameSiteLaxMode, MaxAge: -1},
		{Name: "crm_refresh", Path: "/api/auth", HTTPOnly: true, Secure: secure, SameSite: fiber.CookieSameSiteLaxMode, MaxAge: -1},
		{Name: "crm_impersonator", Path: "/api/auth/impersonation", HTTPOnly: true, Secure: secure, SameSite: fiber.CookieSameSiteLaxMode, MaxAge: -1},
	} {
		current := cookie
		c.Cookie(&current)
	}
}

func AuthLogout(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		sessionID, _ := c.Locals("session_id").(string)
		userID, _ := c.Locals("user_id").(string)
		_, _ = svc.DB.Exec(`
			UPDATE refresh_tokens SET revoked_at = NOW()
			WHERE session_id = $1 AND user_id = $2
		`, sessionID, userID)
		clearAuthCookies(c, svc)
		return c.JSON(fiber.Map{"message": "Sessão encerrada"})
	}
}

func EndImpersonation(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		originalAccess := c.Cookies("crm_impersonator")
		if originalAccess == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Não existe impersonação ativa"})
		}
		_, _ = svc.DB.Exec(`
			UPDATE refresh_tokens SET revoked_at = NOW()
			WHERE session_id = $1 AND user_id = $2
		`, c.Locals("session_id"), c.Locals("user_id"))
		secure := strings.EqualFold(svc.Config.AppEnv, "production")
		c.Cookie(&fiber.Cookie{
			Name: "crm_access", Value: originalAccess, Path: "/", HTTPOnly: true,
			Secure: secure, SameSite: fiber.CookieSameSiteLaxMode,
			MaxAge: int(svc.Config.JWTExpiration.Seconds()),
		})
		c.Cookie(&fiber.Cookie{
			Name: "crm_impersonator", Path: "/api/auth/impersonation", HTTPOnly: true,
			Secure: secure, SameSite: fiber.CookieSameSiteLaxMode, MaxAge: -1,
		})
		clearSupportCookie(c, secure)
		return c.JSON(fiber.Map{"message": "Sessão administrativa restaurada"})
	}
}

func GetCurrentSessions(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		rows, err := svc.DB.Query(`
			SELECT session_id, COALESCE(device_name, ''), COALESCE(ip_address, ''),
			       COALESCE(user_agent, ''), COALESCE(last_used_at, created_at),
			       expires_at, session_id = $2
			FROM refresh_tokens
			WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > NOW()
			ORDER BY COALESCE(last_used_at, created_at) DESC
		`, c.Locals("user_id").(string), c.Locals("session_id").(string))
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível carregar as sessões"})
		}
		defer rows.Close()
		sessions := []fiber.Map{}
		for rows.Next() {
			var id, device, ip, userAgent string
			var lastUsed, expiresAt time.Time
			var current bool
			if rows.Scan(&id, &device, &ip, &userAgent, &lastUsed, &expiresAt, &current) == nil {
				sessions = append(sessions, fiber.Map{
					"id": id, "device_name": device, "ip_address": ip,
					"user_agent": userAgent, "last_used_at": lastUsed,
					"expires_at": expiresAt, "current": current,
				})
			}
		}
		return c.JSON(fiber.Map{"sessions": sessions})
	}
}

func RevokeCurrentSession(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		sessionID := c.Params("id")
		currentID := c.Locals("session_id").(string)
		if sessionID == currentID {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Use sair para encerrar a sessão atual"})
		}
		result, err := svc.DB.Exec(`
			UPDATE refresh_tokens SET revoked_at = NOW()
			WHERE session_id = $1 AND user_id = $2 AND revoked_at IS NULL
		`, sessionID, c.Locals("user_id").(string))
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível revogar a sessão"})
		}
		count, _ := result.RowsAffected()
		if count == 0 {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Sessão não encontrada"})
		}
		return c.JSON(fiber.Map{"message": "Sessão revogada"})
	}
}

func AuthForgotPassword(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var req services.ForgotPasswordRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}

		req.Email = strings.TrimSpace(req.Email)
		if req.Email == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o e-mail"})
		}

		if err := svc.Auth.RequestPasswordReset(&req); err != nil {
			log.Printf("[AUTH] password reset failed: %v", err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível enviar o e-mail de recuperação. Tente novamente mais tarde."})
		}

		return c.JSON(fiber.Map{
			"message": "If this email exists, a password reset link was sent",
		})
	}
}

func AuthResetPassword(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var req services.ResetPasswordRequest
		if err := c.BodyParser(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}

		if err := svc.Auth.ResetPassword(&req); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}

		return c.JSON(fiber.Map{"message": "Password updated"})
	}
}

func GetCurrentUser(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		user, err := svc.Auth.GetUserByID(userID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		return c.JSON(user)
	}
}

func UpdateCurrentUser(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)

		var body struct {
			Name  string `json:"name"`
			Phone string `json:"phone"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		body.Name = strings.TrimSpace(body.Name)
		body.Phone = strings.TrimSpace(body.Phone)
		if body.Name == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe o nome"})
		}

		_, err := svc.DB.Exec(`
			UPDATE users SET name = $1, phone = NULLIF($2, ''), updated_at = NOW()
			WHERE id = $3 AND company_id = $4
		`, body.Name, body.Phone, userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		user, err := svc.Auth.GetUserByID(userID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		return c.JSON(user)
	}
}

func UpdateCurrentUserSettings(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)

		var body struct {
			SpellcheckEnabled *bool `json:"spellcheck_enabled"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		if body.SpellcheckEnabled == nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "spellcheck_enabled is required"})
		}

		_, err := svc.DB.Exec(`
			UPDATE users SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), '{spellcheck_enabled}', to_jsonb($1::boolean), true), updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, *body.SpellcheckEnabled, userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		user, err := svc.Auth.GetUserByID(userID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		return c.JSON(user)
	}
}

func UpdateCurrentUserStatus(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)

		var body struct {
			Status string `json:"status"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}

		status := strings.ToLower(strings.TrimSpace(body.Status))
		// Offline is not something a user chooses: it follows from not being
		// connected, so it can't be set by hand (and would be overwritten the
		// moment they next connect anyway).
		if status != "online" && status != "busy" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Status inválido. Use online ou ocupado; offline é automático."})
		}
		_, err := svc.DB.Exec(`
			UPDATE users SET availability_status = $1, last_seen_at = NOW(), updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, status, userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		user, err := svc.Auth.GetUserByID(userID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		return c.JSON(user)
	}
}

func UploadCurrentUserAvatar(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)

		file, err := c.FormFile("avatar")
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Selecione uma foto"})
		}
		if file.Size > 3*1024*1024 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "A foto deve ter no máximo 3 MB"})
		}

		ext := strings.ToLower(filepath.Ext(file.Filename))
		if ext != ".jpg" && ext != ".jpeg" && ext != ".png" && ext != ".webp" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Envie uma imagem JPG, PNG ou WEBP"})
		}

		dir := "/app/uploads/avatars"
		if err := os.MkdirAll(dir, 0755); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar a foto"})
		}

		filename := fmt.Sprintf("%s-%d%s", userID, time.Now().UnixNano(), ext)
		dst := filepath.Join(dir, filename)
		if err := c.SaveFile(file, dst); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar a foto"})
		}

		avatarURL := "/uploads/avatars/" + filename
		_, err = svc.DB.Exec(`
			UPDATE users SET avatar_url = $1, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, avatarURL, userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}

		user, err := svc.Auth.GetUserByID(userID)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		return c.JSON(user)
	}
}

func UpdateCurrentUserPassword(svc *services.Container) fiber.Handler {
	return func(c *fiber.Ctx) error {
		userID := c.Locals("user_id").(string)
		companyID := c.Locals("company_id").(string)

		var body struct {
			CurrentPassword string `json:"current_password"`
			NewPassword     string `json:"new_password"`
		}
		if err := c.BodyParser(&body); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Dados inválidos"})
		}
		if body.CurrentPassword == "" || body.NewPassword == "" {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Informe a senha atual e a nova senha"})
		}
		if len(body.NewPassword) < 8 {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "A nova senha precisa ter pelo menos 8 caracteres"})
		}

		var passwordHash string
		err := svc.DB.QueryRow(`
			SELECT password_hash FROM users WHERE id = $1 AND company_id = $2
		`, userID, companyID).Scan(&passwordHash)
		if err != nil {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Usuário não encontrado"})
		}
		if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(body.CurrentPassword)); err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "A senha atual está incorreta"})
		}

		newHash, err := bcrypt.GenerateFromPassword([]byte(body.NewPassword), bcrypt.DefaultCost)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Não foi possível salvar a nova senha"})
		}

		_, err = svc.DB.Exec(`
			UPDATE users SET password_hash = $1, updated_at = NOW()
			WHERE id = $2 AND company_id = $3
		`, string(newHash), userID, companyID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
		}
		_, _ = svc.DB.Exec(`
			UPDATE refresh_tokens SET revoked_at = NOW()
			WHERE user_id = $1 AND session_id <> $2 AND revoked_at IS NULL
		`, userID, c.Locals("session_id"))

		return c.JSON(fiber.Map{"message": "Password updated"})
	}
}
