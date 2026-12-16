package middleware

import (
	"net"
	"strings"

	"github.com/gofiber/fiber/v2"
)

// ClientIPHeader feeds c.IP(). ClientIP overwrites it on every request, so a
// visitor cannot choose its value.
const ClientIPHeader = "X-Crm-Client-Ip"

// ClientIP finds the visitor behind the reverse proxy. Without it every user
// had the proxy's address, and one rate limit was shared by everybody.
func ClientIP() fiber.Handler {
	return func(c *fiber.Ctx) error {
		ip := resolveClientIP(c.Context().RemoteIP(), c.Get(fiber.HeaderXForwardedFor))
		c.Request().Header.Set(ClientIPHeader, ip)
		return c.Next()
	}
}

// resolveClientIP reads X-Forwarded-For only when the connection comes from
// the private network, where the proxy is. It walks from the right, because
// each proxy appends the address it saw and the left part can be forged.
func resolveClientIP(remote net.IP, forwardedFor string) string {
	if !isInternalIP(remote) {
		return remote.String()
	}
	client := remote
	parts := strings.Split(forwardedFor, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(parts[i]))
		if ip == nil {
			break
		}
		client = ip
		if !isInternalIP(ip) {
			break
		}
	}
	return client.String()
}

func isInternalIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}
