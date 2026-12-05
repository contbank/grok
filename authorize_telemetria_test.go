package grok_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/contbank/grok"
	"github.com/contbank/grok/telemetria"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Regressão: as chamadas de saída do grok à API de autorização/contas precisam levar o contexto da requisição,
// senão o Transporte não vê trace e a chamada sai sem traceparent (trace quebrado entre serviços).
func TestChamadasDeSaidaDoAuthorizeLevamTraceparent(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.TraceContext{})

	anterior := http.DefaultTransport
	http.DefaultTransport = telemetria.Transporte(nil)
	t.Cleanup(func() { http.DefaultTransport = anterior })

	var recebido []string
	destino := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recebido = append(recebido, r.Header.Get("traceparent"))
	}))
	defer destino.Close()

	auth := &grok.APIAuthorize{}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(telemetria.Gin())
	r.GET("/x", func(c *gin.Context) {
		for _, chamada := range []func() (*http.Response, error){
			func() (*http.Response, error) { return auth.PostAuthorization(c, "read:x", destino.URL) },
			func() (*http.Response, error) { return auth.GetAccounts(c, "1", destino.URL+"/:account_id") },
		} {
			resp, err := chamada()
			require.NoError(t, err)
			resp.Body.Close()
		}
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	r.ServeHTTP(httptest.NewRecorder(), req)

	require.Len(t, recebido, 2)
	for _, tp := range recebido {
		assert.True(t, strings.HasPrefix(tp, "00-"+traceID+"-"), "a chamada de saída deve continuar o mesmo trace, veio %q", tp)
	}
}
