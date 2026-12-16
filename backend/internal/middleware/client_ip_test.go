package middleware

import (
	"io"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestResolveClientIP(t *testing.T) {
	for _, test := range [][3]string{
		{"10.0.0.2", "200.1.1.1", "200.1.1.1"},
		{"10.0.0.2", "1.2.3.4, 200.1.1.1", "200.1.1.1"},
		{"10.0.0.2", "200.1.1.1, 172.18.0.3", "200.1.1.1"},
		{"10.0.0.2", "192.168.0.9", "192.168.0.9"},
		{"10.0.0.2", "", "10.0.0.2"},
		{"10.0.0.2", "lixo", "10.0.0.2"},
		{"189.2.2.2", "1.2.3.4", "189.2.2.2"},
	} {
		if got := resolveClientIP(net.ParseIP(test[0]), test[1]); got != test[2] {
			t.Errorf("remote %s, forwarded %q: got %s, want %s", test[0], test[1], got, test[2])
		}
	}
}

func TestClientIPHeaderCannotBeForged(t *testing.T) {
	app := fiber.New(fiber.Config{ProxyHeader: ClientIPHeader})
	app.Use(ClientIP())
	app.Get("/", func(c *fiber.Ctx) error { return c.SendString(c.IP()) })
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(ClientIPHeader, "1.2.3.4")
	response, err := app.Test(request)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(response.Body); string(body) == "1.2.3.4" {
		t.Fatal("the visitor chose its own address")
	}
}
