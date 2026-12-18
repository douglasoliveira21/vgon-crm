package handlers

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func TestFriendlyErrors(t *testing.T) {
	app := fiber.New()
	app.Use(FriendlyErrors())
	reply := func(status int, text string) fiber.Handler {
		return func(c *fiber.Ctx) error {
			return c.Status(status).JSON(fiber.Map{"error": text, "code": "x"})
		}
	}
	app.Get("/english", reply(400, "Invalid request"))
	app.Get("/database", reply(500, `pq: column "nome" does not exist`))
	app.Get("/uuid", reply(500, `pq: invalid input syntax for type uuid: "abc"`))
	app.Get("/failed", reply(500, "Failed to create user: boom"))
	app.Get("/portuguese", reply(400, "Informe o nome"))
	app.Get("/ok", func(c *fiber.Ctx) error { return c.JSON(fiber.Map{"error": "Invalid request"}) })
	for path, want := range map[string]string{
		"/english":    `400 {"code":"x","error":"Dados inválidos. Confira e tente novamente."}`,
		"/database":   `500 {"code":"x","error":"Erro interno. Tente novamente em instantes."}`,
		"/uuid":       `404 {"code":"x","error":"Registro não encontrado"}`,
		"/failed":     `500 {"code":"x","error":"Não foi possível concluir a operação. Tente novamente."}`,
		"/portuguese": `400 {"code":"x","error":"Informe o nome"}`,
		"/ok":         `200 {"error":"Invalid request"}`,
	} {
		response, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		if got := strings.TrimSpace(string(body)); response.StatusCode != atoiStatus(want) || !strings.HasSuffix(want, got) {
			t.Errorf("%s = %d %s", path, response.StatusCode, got)
		}
	}
}

func atoiStatus(want string) int {
	status := 0
	for _, r := range want[:3] {
		status = status*10 + int(r-'0')
	}
	return status
}
