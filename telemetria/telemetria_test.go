package telemetria

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/event"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

// preparar liga um TracerProvider de teste e devolve o gravador de spans.
func preparar(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	gravador := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(gravador))
	anterior := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTracerProvider(anterior) })
	return gravador
}

// dentroDeTrace devolve um contexto com um span aberto (o "pai").
func dentroDeTrace(t *testing.T) (context.Context, trace.Span) {
	t.Helper()
	return otel.Tracer("teste").Start(context.Background(), "pai")
}

func TestGinContinuaTraceDeQuemChamou(t *testing.T) {
	gravador := preparar(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Gin())
	r.GET("/accounts/:id", func(c *gin.Context) {
		assert.True(t, ComTrace(c.Request.Context()), "o handler deve receber o contexto com o trace")
		c.Status(http.StatusInternalServerError)
	})

	req := httptest.NewRequest(http.MethodGet, "/accounts/12345678900?cpf=1", nil)
	req.Header.Set("traceparent", traceparent)
	r.ServeHTTP(httptest.NewRecorder(), req)

	spans := gravador.Ended()
	require.Len(t, spans, 1)
	s := spans[0]
	assert.Equal(t, trace.SpanKindServer, s.SpanKind())
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", s.SpanContext().TraceID().String())
	assert.Equal(t, "00f067aa0ba902b7", s.Parent().SpanID().String())
	assert.Equal(t, "GET /accounts/:id", s.Name(), "só o modelo da rota, nunca o caminho com documento")
	assert.Equal(t, codes.Error, s.Status().Code, "5xx marca o span com erro")
	for _, a := range s.Attributes() {
		assert.NotContains(t, a.Value.Emit(), "12345678900")
	}
}

func TestGinIgnoraHealthz(t *testing.T) {
	gravador := preparar(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Gin())
	r.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Empty(t, gravador.Ended())
}

func TestPublicandoEConsumindoMesmoTrace(t *testing.T) {
	gravador := preparar(t)
	ctx, pai := dentroDeTrace(t)

	msg := amqp.Publishing{}
	_, fimPublicar := Publicando(ctx, "charge_created", "", &msg)
	require.NotEmpty(t, msg.Headers["traceparent"], "o traceparent vai nos headers da mensagem")
	fimPublicar(nil)

	// o consumidor lê os headers que chegaram na entrega
	_, fimConsumir := Consumindo(context.Background(), "charge-fila", amqp.Delivery{Headers: msg.Headers})
	fimConsumir(nil)
	pai.End()

	var produtor, consumidor sdktrace.ReadOnlySpan
	for _, s := range gravador.Ended() {
		switch s.SpanKind() {
		case trace.SpanKindProducer:
			produtor = s
		case trace.SpanKindConsumer:
			consumidor = s
		}
	}
	require.NotNil(t, produtor)
	require.NotNil(t, consumidor)
	assert.Equal(t, produtor.SpanContext().TraceID(), consumidor.SpanContext().TraceID())
	assert.Equal(t, produtor.SpanContext().SpanID(), consumidor.Parent().SpanID(), "o PRODUCER é o pai do CONSUMER")
}

func TestConsumindoMarcaErro(t *testing.T) {
	gravador := preparar(t)
	_, fim := Consumindo(context.Background(), "fila", amqp.Delivery{})
	fim(assert.AnError)
	spans := gravador.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, codes.Error, spans[0].Status().Code)
	assert.Empty(t, spans[0].Status().Description, "a mensagem do erro pode ter dado pessoal")
}

func comandoMongo(t *testing.T) *event.CommandStartedEvent {
	t.Helper()
	raw, err := bson.Marshal(bson.D{{Key: "find", Value: "contas"}, {Key: "filter", Value: bson.D{{Key: "cpf", Value: "12345678900"}}}})
	require.NoError(t, err)
	return &event.CommandStartedEvent{Command: raw, CommandName: "find", DatabaseName: "accounts", RequestID: 7}
}

func TestMongoForaDeTraceNaoCriaSpan(t *testing.T) {
	gravador := preparar(t)
	m := MonitorMongo()
	m.Started(context.Background(), comandoMongo(t))
	m.Succeeded(context.Background(), &event.CommandSucceededEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 7}})
	assert.Empty(t, gravador.Ended())
}

func TestMongoComTraceCriaSpanSemComando(t *testing.T) {
	gravador := preparar(t)
	ctx, pai := dentroDeTrace(t)
	m := MonitorMongo()
	m.Started(ctx, comandoMongo(t))
	m.Succeeded(ctx, &event.CommandSucceededEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 7}})
	pai.End()

	var filho sdktrace.ReadOnlySpan
	for _, s := range gravador.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			filho = s
		}
	}
	require.NotNil(t, filho)
	assert.Equal(t, "find accounts.contas", filho.Name())
	assert.Equal(t, pai.SpanContext().SpanID(), filho.Parent().SpanID())
	for _, a := range filho.Attributes() {
		assert.NotContains(t, a.Value.Emit(), "12345678900", "o filtro nunca vai para o span")
	}
}

func TestMongoFalhaMarcaErroSemMensagem(t *testing.T) {
	gravador := preparar(t)
	ctx, pai := dentroDeTrace(t)
	m := MonitorMongo()
	m.Started(ctx, comandoMongo(t))
	m.Failed(ctx, &event.CommandFailedEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 7}, Failure: "E11000 dup key: { cpf: \"12345678900\" }"})
	pai.End()
	for _, s := range gravador.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			assert.Equal(t, codes.Error, s.Status().Code)
			assert.Empty(t, s.Status().Description)
		}
	}
}

func TestRedisForaDeTraceNaoCriaSpan(t *testing.T) {
	gravador := preparar(t)
	cmd := redis.NewCmd(context.Background(), "get", "chave-com-cpf-12345678900")
	h := GanchoRedis{}
	ctx, _ := h.BeforeProcess(context.Background(), cmd)
	_ = h.AfterProcess(ctx, cmd)
	assert.Empty(t, gravador.Ended())
}

func TestRedisComTraceCriaSpanSoComONomeDoComando(t *testing.T) {
	gravador := preparar(t)
	ctx, pai := dentroDeTrace(t)
	cmd := redis.NewCmd(ctx, "get", "chave-com-cpf-12345678900")
	h := GanchoRedis{}
	ctx2, _ := h.BeforeProcess(ctx, cmd)
	_ = h.AfterProcess(ctx2, cmd)
	pai.End()

	var filho sdktrace.ReadOnlySpan
	for _, s := range gravador.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			filho = s
		}
	}
	require.NotNil(t, filho)
	assert.Equal(t, "redis get", filho.Name())
	for _, a := range filho.Attributes() {
		assert.NotContains(t, a.Value.Emit(), "12345678900", "chave e valor nunca vão para o span")
	}
}

func TestTransporteSoDentroDeTrace(t *testing.T) {
	gravador := preparar(t)
	var recebido string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recebido = r.Header.Get("traceparent")
	}))
	defer srv.Close()
	cli := &http.Client{Transport: Transporte(http.DefaultTransport)}

	// fora de trace: sem span e sem traceparent
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := cli.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Empty(t, gravador.Ended())
	assert.Empty(t, recebido)

	// dentro de trace: span CLIENT e traceparent enviado
	ctx, pai := dentroDeTrace(t)
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err = cli.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	pai.End()
	assert.NotEmpty(t, recebido)
	temCliente := false
	for _, s := range gravador.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			temCliente = true
		}
	}
	assert.True(t, temCliente)
}

func TestLogComContextoTemTraceID(t *testing.T) {
	preparar(t)
	ctx, pai := dentroDeTrace(t)
	defer pai.End()

	g := ganchoLog{}
	comCtx := logrus.NewEntry(logrus.New()).WithContext(ctx)
	require.NoError(t, g.Fire(comCtx))
	assert.Equal(t, pai.SpanContext().TraceID().String(), comCtx.Data["trace.id"])
	assert.Equal(t, pai.SpanContext().SpanID().String(), comCtx.Data["span.id"])

	semCtx := logrus.NewEntry(logrus.New())
	require.NoError(t, g.Fire(semCtx))
	assert.NotContains(t, semCtx.Data, "trace.id")
}

func TestJobAbreRaizNova(t *testing.T) {
	gravador := preparar(t)
	ctx, pai := dentroDeTrace(t)
	_, fim := Job(ctx, "boletos-schedule-update")
	fim(nil)
	pai.End()
	for _, s := range gravador.Ended() {
		if s.Name() == "boletos-schedule-update" {
			assert.False(t, s.Parent().IsValid(), "o job é raiz, não filho de quem o disparou")
			assert.NotEqual(t, pai.SpanContext().TraceID(), s.SpanContext().TraceID())
		}
	}
}

func TestIniciarDesligadoNaoExportaNada(t *testing.T) {
	gravador := preparar(t)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	antes := http.DefaultTransport
	provedor := otel.GetTracerProvider()

	encerrar, err := Iniciar(context.Background())
	require.NoError(t, err)
	encerrar()

	assert.Same(t, provedor, otel.GetTracerProvider(), "o provedor não pode ser trocado")
	assert.Equal(t, antes, http.DefaultTransport, "o transporte padrão não pode ser trocado")
	assert.Empty(t, gravador.Ended())
}

func TestIniciarSemEndpointNaoLigaNada(t *testing.T) {
	os.Unsetenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	t.Setenv("OTEL_SDK_DISABLED", "")
	antes := http.DefaultTransport
	encerrar, err := Iniciar(context.Background())
	require.NoError(t, err)
	encerrar()
	assert.Equal(t, antes, http.DefaultTransport)
}
