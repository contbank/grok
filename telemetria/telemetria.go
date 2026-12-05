// Package telemetria liga o OpenTelemetry (traces) nos serviços que usam a grok.
//
// Regras:
//   - Sem OTEL_EXPORTER_OTLP_ENDPOINT, ou com OTEL_SDK_DISABLED=true, Iniciar não liga nada.
//   - Spans de banco, fila e HTTP de saída só existem dentro de um trace já aberto (requisição, mensagem ou job).
//   - Nunca gravar corpo, cabeçalho, query string, filtro do Mongo, chave ou valor do Redis.
//
// Este pacote não importa a grok raiz (evita ciclo de importação): a grok é quem importa este pacote.
package telemetria

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
	"go.mongodb.org/mongo-driver/event"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// tracer é obtido a cada uso: assim acompanha o provedor registrado pelo Iniciar, seja qual for a ordem.
func tracer() trace.Tracer { return otel.Tracer("github.com/contbank/grok/telemetria") }

// guardado antes de o Iniciar trocar o padrão: evita envolver duas vezes (span em dobro)
var transporteOriginal = http.DefaultTransport

// Iniciar lê as variáveis OTEL_* padrão. Sem OTEL_EXPORTER_OTLP_ENDPOINT, ou com OTEL_SDK_DISABLED=true,
// não liga nada: a app roda como hoje. Chamar uma vez, no começo do comando, antes de montar servidor,
// clientes e consumidores; chamar o encerrar() devolvido no fim.
func Iniciar(ctx context.Context) (encerrar func(), err error) {
	encerrar = func() {}
	if os.Getenv("OTEL_SDK_DISABLED") == "true" || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return encerrar, nil
	}
	exp, err := otlptracehttp.New(ctx) // OTEL_EXPORTER_OTLP_ENDPOINT/_HEADERS/_TIMEOUT
	if err != nil {
		return encerrar, err
	}
	res := resource.Default() // OTEL_SERVICE_NAME e OTEL_RESOURCE_ATTRIBUTES
	if v := os.Getenv("VERSAO_APP"); v != "" {
		res, _ = resource.Merge(res, resource.NewSchemaless(attribute.String("service.version", v)))
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res)) // amostragem: OTEL_TRACES_SAMPLER
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{}) // só traceparent: nada de baggage indo a parceiros
	http.DefaultTransport = Transporte(nil)
	logrus.AddHook(ganchoLog{})
	encerrar = func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tp.Shutdown(c) // descarrega o que falta: essencial em CronJob, que termina logo
	}
	logrus.RegisterExitHandler(encerrar) // logrus.Fatal chama os.Exit e pula os defer
	return encerrar, nil
}

// resolver devolve um contexto que enxerga o trace da requisição mesmo quando o serviço passou o *gin.Context como
// ctx (o padrão nos controllers). O *gin.Context não entrega o contexto da requisição em Value(): no gin 1.7 nunca,
// e no 1.8+ só com engine.ContextWithFallback ligado, que por padrão não está. Ligar o fallback faria o cancelamento
// do cliente propagar para as chamadas de saída; aqui só se copia o span, então Done/Err ficam como estão.
//
// O *gin.Context costuma chegar embrulhado: o http.Client com Timeout cria um context.WithDeadline em volta dele antes
// do RoundTripper, e os services usam WithTimeout/WithValue/errgroup. Por isso não basta a asserção de tipo: o
// Value(0) do gin devolve a *http.Request em todas as versões (1.7 a 1.9), e os contextos embrulhados repassam o
// Value ao pai.
func resolver(ctx context.Context) context.Context {
	novo, _ := resolverMudou(ctx)
	return novo
}

// resolverMudou é o resolver que também diz se trocou o contexto.
func resolverMudou(ctx context.Context) (context.Context, bool) {
	if ctx == nil || trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, false
	}
	req := requisicaoDoGin(ctx)
	if req == nil {
		return ctx, false
	}
	span := trace.SpanFromContext(req.Context())
	if !span.SpanContext().IsValid() {
		return ctx, false
	}
	return trace.ContextWithSpan(ctx, span), true
}

// requisicaoDoGin devolve a requisição de um *gin.Context, mesmo embrulhado por outros contextos.
func requisicaoDoGin(ctx context.Context) *http.Request {
	if gc, ok := ctx.(*gin.Context); ok {
		return gc.Request
	}
	req, _ := ctx.Value(0).(*http.Request) // chave 0 do gin: devolve c.Request
	return req
}

// ComTrace diz se o contexto já está dentro de um trace (inclusive o de um *gin.Context).
func ComTrace(ctx context.Context) bool {
	return trace.SpanContextFromContext(resolver(ctx)).IsValid()
}

// Gin abre o span de entrada (SERVER) de cada requisição e continua o trace de quem chamou (traceparent).
func Gin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.Path == "/healthz" {
			c.Next()
			return
		}
		ctx := otel.GetTextMapPropagator().Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		ctx, span := tracer().Start(ctx, c.Request.Method,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("http.request.method", c.Request.Method)))
		defer span.End()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
		rota := c.FullPath() // modelo da rota (/accounts/:id), nunca o caminho com documento
		if rota == "" {
			rota = "sem rota"
		}
		span.SetName(c.Request.Method + " " + rota)
		st := c.Writer.Status()
		span.SetAttributes(attribute.String("http.route", rota), attribute.Int("http.response.status_code", st))
		if st >= 500 {
			span.SetStatus(codes.Error, "")
		}
	}
}

// Transporte cria o span de saída (CLIENT) e manda o traceparent. Só dentro de um trace já aberto.
func Transporte(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = transporteOriginal
	}
	return transporteResolvido{otelhttp.NewTransport(base,
		otelhttp.WithFilter(func(r *http.Request) bool { return ComTrace(r.Context()) }),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if alvo := r.Header.Get("X-Amz-Target"); alvo != "" { // KMS, Secrets Manager, SQS
				return "AWS " + alvo
			}
			return r.Method + " " + r.URL.Host
		}))}
}

// transporteResolvido troca o contexto da requisição por um que enxerga o trace quando ele é um *gin.Context.
type transporteResolvido struct{ base http.RoundTripper }

func (t transporteResolvido) RoundTrip(r *http.Request) (*http.Response, error) {
	if novo, mudou := resolverMudou(r.Context()); mudou {
		r = r.WithContext(novo)
	}
	return t.base.RoundTrip(r)
}

// MonitorMongo: um span por comando, só dentro de um trace aberto. Sem o comando/filtro (pode ter documento).
func MonitorMongo() *event.CommandMonitor {
	var abertos sync.Map // RequestID -> trace.Span
	return &event.CommandMonitor{
		Started: func(ctx context.Context, e *event.CommandStartedEvent) {
			ctx = resolver(ctx)
			if !ComTrace(ctx) {
				return // fora de requisição, mensagem ou job: sem span solto
			}
			colecao, _ := e.Command.Lookup(e.CommandName).StringValueOK()
			_, span := tracer().Start(ctx, e.CommandName+" "+e.DatabaseName+"."+colecao,
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(
					attribute.String("db.system", "mongodb"),
					attribute.String("db.namespace", e.DatabaseName),
					attribute.String("db.collection.name", colecao),
					attribute.String("db.operation.name", e.CommandName),
				))
			abertos.Store(e.RequestID, span)
		},
		Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
			if s, ok := abertos.LoadAndDelete(e.RequestID); ok {
				s.(trace.Span).End()
			}
		},
		Failed: func(_ context.Context, e *event.CommandFailedEvent) {
			if s, ok := abertos.LoadAndDelete(e.RequestID); ok {
				span := s.(trace.Span)
				span.SetStatus(codes.Error, "") // sem e.Failure: o E11000 traz o valor da chave duplicada
				span.End()
			}
		},
	}
}

// GanchoRedis: span por comando, só com o nome do comando (nunca chave nem valor).
type GanchoRedis struct{}

func (GanchoRedis) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if !ComTrace(ctx) {
		return ctx, nil
	}
	ctx = resolver(ctx)
	ctx, _ = tracer().Start(ctx, "redis "+cmd.Name(), trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system", "redis"), attribute.String("db.operation.name", cmd.Name())))
	return ctx, nil
}

func (GanchoRedis) AfterProcess(ctx context.Context, cmd redis.Cmder) error {
	if !ComTrace(ctx) {
		return nil
	}
	span := trace.SpanFromContext(ctx)
	if err := cmd.Err(); err != nil && err != redis.Nil {
		span.SetStatus(codes.Error, "")
	}
	span.End()
	return nil
}

func (GanchoRedis) BeforeProcessPipeline(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
	if !ComTrace(ctx) {
		return ctx, nil
	}
	ctx = resolver(ctx)
	ctx, _ = tracer().Start(ctx, "redis pipeline", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system", "redis"), attribute.Int("db.operation.batch.size", len(cmds))))
	return ctx, nil
}

func (GanchoRedis) AfterProcessPipeline(ctx context.Context, _ []redis.Cmder) error {
	if !ComTrace(ctx) {
		return nil
	}
	trace.SpanFromContext(ctx).End()
	return nil
}

// cabecalhos adapta amqp.Table ao propagador.
type cabecalhos amqp.Table

func (c cabecalhos) Get(k string) string { v, _ := c[k].(string); return v }
func (c cabecalhos) Set(k, v string)     { c[k] = v }
func (c cabecalhos) Keys() []string {
	ks := make([]string, 0, len(c))
	for k := range c {
		ks = append(ks, k)
	}
	return ks
}

func atributosFila(op, destino, chave string) trace.SpanStartOption {
	return trace.WithAttributes(
		attribute.String("messaging.system", "rabbitmq"),
		attribute.String("messaging.operation.type", op),
		attribute.String("messaging.destination.name", destino),
		attribute.String("messaging.rabbitmq.destination.routing_key", chave),
	)
}

func terminar(span trace.Span) func(error) {
	return func(err error) {
		if err != nil {
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}
}

// Publicando: span PRODUCER + traceparent nos headers da mensagem.
func Publicando(ctx context.Context, exchange, chave string, msg *amqp.Publishing) (context.Context, func(error)) {
	destino := exchange
	if destino == "" {
		destino = chave // exchange padrão: a chave é o nome da fila
	}
	ctx, span := tracer().Start(ctx, "publish "+destino, trace.WithSpanKind(trace.SpanKindProducer), atributosFila("publish", destino, chave))
	if msg.Headers == nil {
		msg.Headers = amqp.Table{}
	}
	otel.GetTextMapPropagator().Inject(ctx, cabecalhos(msg.Headers))
	return ctx, terminar(span)
}

// Consumindo: span CONSUMER de uma mensagem, filho de quem publicou.
func Consumindo(ctx context.Context, fila string, d amqp.Delivery) (context.Context, func(error)) {
	ctx = otel.GetTextMapPropagator().Extract(ctx, cabecalhos(d.Headers))
	ctx, span := tracer().Start(ctx, "process "+fila, trace.WithSpanKind(trace.SpanKindConsumer), atributosFila("process", fila, d.RoutingKey))
	return ctx, terminar(span)
}

// Job abre a raiz de uma execução (CronJob, schedule, volta de laço que achou trabalho).
func Job(ctx context.Context, nome string) (context.Context, func(error)) {
	ctx, span := tracer().Start(ctx, nome, trace.WithNewRoot())
	return ctx, terminar(span)
}

// ganchoLog põe trace.id e span.id (nomes do ECS) em cada linha registrada com contexto.
type ganchoLog struct{}

func (ganchoLog) Levels() []logrus.Level { return logrus.AllLevels }

func (ganchoLog) Fire(e *logrus.Entry) error {
	if e.Context == nil {
		return nil
	}
	if sc := trace.SpanContextFromContext(resolver(e.Context)); sc.IsValid() {
		e.Data["trace.id"] = sc.TraceID().String()
		e.Data["span.id"] = sc.SpanID().String()
	}
	return nil
}
