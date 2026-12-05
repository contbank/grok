package telemetria

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/event"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Os controllers dos serviços passam o próprio *gin.Context como ctx para os services. O *gin.Context não entrega o
// contexto da requisição em Value() (no gin 1.7 nunca; no 1.8+ só com ContextWithFallback, desligado por padrão),
// então, sem o resolver, as chamadas de saída, o Mongo, o Redis e o log ficariam fora do trace.

// dentroDeRequisicao sobe um engine com o Gin() e roda fn com o *gin.Context da requisição (com traceparent).
func dentroDeRequisicao(t *testing.T, fn func(c *gin.Context)) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Gin())
	r.GET("/x", func(c *gin.Context) { fn(c); c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", traceparent)
	r.ServeHTTP(httptest.NewRecorder(), req)
}

func TestGinContextComoCtxNaoEnxergaOTraceSemOResolver(t *testing.T) {
	preparar(t)
	dentroDeRequisicao(t, func(c *gin.Context) {
		assert.False(t, trace.SpanContextFromContext(c).IsValid(), "premissa: o *gin.Context cru não traz o trace")
		assert.True(t, ComTrace(c), "o ComTrace enxerga o trace da requisição")
	})
}

func TestTransporteComGinContextComoCtx(t *testing.T) {
	preparar(t)
	var recebido string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recebido = r.Header.Get("traceparent")
	}))
	defer srv.Close()
	cli := &http.Client{Transport: Transporte(http.DefaultTransport)}

	dentroDeRequisicao(t, func(c *gin.Context) {
		req, err := http.NewRequestWithContext(c, http.MethodGet, srv.URL, nil) // o serviço passa o c como ctx
		require.NoError(t, err)
		resp, err := cli.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	})
	assert.True(t, strings.HasPrefix(recebido, "00-4bf92f3577b34da6a3ce929d0e0e4736-"), "veio %q", recebido)
}

func TestTransporteComGinContextNaoPropagaCancelamento(t *testing.T) {
	preparar(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	cli := &http.Client{Transport: Transporte(http.DefaultTransport)}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Gin())
	r.GET("/x", func(c *gin.Context) {
		// o cliente da requisição "desconectou": o contexto dela foi cancelado
		cancelada, cancelar := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(cancelada)
		cancelar()

		req, _ := http.NewRequestWithContext(c, http.MethodGet, srv.URL, nil)
		resp, err := cli.Do(req)
		require.NoError(t, err, "a chamada de saída não pode ser cancelada pelo cancelamento da requisição de entrada")
		resp.Body.Close()
	})
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", traceparent)
	r.ServeHTTP(httptest.NewRecorder(), req)
}

func TestMongoComGinContextComoCtx(t *testing.T) {
	gravador := preparar(t)
	m := MonitorMongo()
	dentroDeRequisicao(t, func(c *gin.Context) {
		m.Started(c, comandoMongo(t))
		m.Succeeded(c, &event.CommandSucceededEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 7}})
	})
	var achou bool
	for _, s := range gravador.Ended() {
		if s.SpanKind() == trace.SpanKindClient && s.Name() == "find accounts.contas" {
			achou = true
			assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", s.SpanContext().TraceID().String())
		}
	}
	assert.True(t, achou, "o span do Mongo deve existir dentro do trace da requisição")
}

func TestRedisComGinContextComoCtx(t *testing.T) {
	gravador := preparar(t)
	h := GanchoRedis{}
	dentroDeRequisicao(t, func(c *gin.Context) {
		cmd := redis.NewCmd(c, "get", "chave")
		ctx, _ := h.BeforeProcess(c, cmd)
		_ = h.AfterProcess(ctx, cmd)
	})
	var achou bool
	for _, s := range gravador.Ended() {
		if s.Name() == "redis get" {
			achou = true
			assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", s.SpanContext().TraceID().String())
		}
	}
	assert.True(t, achou)
}

func TestLogComGinContextComoCtx(t *testing.T) {
	preparar(t)
	dentroDeRequisicao(t, func(c *gin.Context) {
		e := logrus.NewEntry(logrus.New()).WithContext(c)
		require.NoError(t, ganchoLog{}.Fire(e))
		assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", e.Data["trace.id"])
	})
}

func TestGinContextForaDeTraceNaoCriaSpan(t *testing.T) {
	gravador := preparar(t)
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/x", nil) // sem Gin(): não há trace
	assert.False(t, ComTrace(c))
	m := MonitorMongo()
	m.Started(c, comandoMongo(t))
	assert.Empty(t, gravador.Ended())
	_ = sdktrace.SpanProcessor(gravador)
}

// O http.Client com Timeout embrulha o contexto da requisição num context.WithDeadline antes de chegar ao
// RoundTripper, e services costumam embrulhar o ctx com WithTimeout/WithValue. O *gin.Context deixa de ser o tipo
// direto, mas Value() continua repassando ao pai. Regressão: o frontend-bff usa http.Client{Timeout: 60s}.

func TestTransporteComClienteComTimeoutEGinContextComoCtx(t *testing.T) {
	preparar(t)
	var recebido string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recebido = r.Header.Get("traceparent")
	}))
	defer srv.Close()
	cli := &http.Client{Timeout: 10 * time.Second, Transport: Transporte(http.DefaultTransport)}

	dentroDeRequisicao(t, func(c *gin.Context) {
		req, err := http.NewRequestWithContext(c, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := cli.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	})
	assert.True(t, strings.HasPrefix(recebido, "00-4bf92f3577b34da6a3ce929d0e0e4736-"), "veio %q", recebido)
}

func TestTransporteComGinContextEmbrulhadoPorWithTimeoutEWithValue(t *testing.T) {
	preparar(t)
	var recebido string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recebido = r.Header.Get("traceparent")
	}))
	defer srv.Close()
	cli := &http.Client{Transport: Transporte(http.DefaultTransport)}

	type chave struct{}
	dentroDeRequisicao(t, func(c *gin.Context) {
		ctx, cancelar := context.WithTimeout(context.WithValue(c, chave{}, "x"), time.Minute)
		defer cancelar()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := cli.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
	})
	assert.True(t, strings.HasPrefix(recebido, "00-4bf92f3577b34da6a3ce929d0e0e4736-"), "veio %q", recebido)
}

func TestMongoELogComGinContextEmbrulhado(t *testing.T) {
	gravador := preparar(t)
	m := MonitorMongo()
	dentroDeRequisicao(t, func(c *gin.Context) {
		ctx, cancelar := context.WithTimeout(c, time.Minute)
		defer cancelar()
		m.Started(ctx, comandoMongo(t))
		m.Succeeded(ctx, &event.CommandSucceededEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 7}})
		e := logrus.NewEntry(logrus.New()).WithContext(ctx)
		require.NoError(t, ganchoLog{}.Fire(e))
		assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", e.Data["trace.id"])
	})
	var achou bool
	for _, s := range gravador.Ended() {
		if s.Name() == "find accounts.contas" {
			achou = true
		}
	}
	assert.True(t, achou)
}
