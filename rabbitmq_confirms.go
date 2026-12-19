package grok

import (
	"context"
	"errors"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
)

// Publisher confirms e `mandatory` opcionais por produtor (RabbitMQ).
//
// Por padrão o produtor continua publicando sem confirmação (fire-and-forget), exatamente como antes. Quem precisa saber
// que o broker recebeu a mensagem pede no construtor:
//
//	grok.NewMessageBrokerProducer(sess, grok.WithPublisherConfirms())
//	grok.NewMessageBrokerProducer(sess, grok.WithPublisherConfirms(), grok.WithMandatory())
//
// Com confirms, o produtor usa um canal PRÓPRIO em modo confirm (o modo vale para o canal inteiro, por isso não dá para
// alternar mensagem a mensagem), separado dos canais dos demais produtores e dos consumidores. Publish só volta com
// sucesso depois do ack do broker. Com mandatory, a mensagem sem fila ligada à exchange não é descartada em silêncio:
// volta ErrPublishUnroutable.
//
// A entrega continua sendo "pelo menos uma vez": se o broker não confirmar a tempo (ErrPublishNotConfirmed) a mensagem
// pode ou não ter sido entregue, e quem republica precisa ter consumidor idempotente.

var (
	// ErrPublishNotConfirmed: o broker não confirmou dentro do prazo (ou a conexão caiu antes do ack). A mensagem pode
	// ter sido entregue; republicar é seguro só com consumidor idempotente.
	ErrPublishNotConfirmed = errors.New("rabbitmq: publish not confirmed by the broker")
	// ErrPublishNacked: o broker recusou a mensagem (nack).
	ErrPublishNacked = errors.New("rabbitmq: publish nacked by the broker")
	// ErrPublishUnroutable: com mandatory, a exchange não tinha nenhuma fila ligada e o broker devolveu a mensagem.
	ErrPublishUnroutable = errors.New("rabbitmq: message returned as unroutable (no queue bound to the exchange)")
)

// DefaultConfirmTimeout é a espera máxima pelo ack do broker.
const DefaultConfirmTimeout = 10 * time.Second

// ProducerOption configura o MessageBrokerProducer. Só vale para RabbitMQ; no SNS é ignorada.
type ProducerOption func(*producerConfig)

type producerConfig struct {
	confirms  bool
	mandatory bool
	timeout   time.Duration
}

// WithPublisherConfirms liga os publisher confirms neste produtor (canal próprio, espera o ack do broker).
func WithPublisherConfirms() ProducerOption {
	return func(c *producerConfig) { c.confirms = true }
}

// WithMandatory liga `mandatory` neste produtor: mensagem sem rota volta como ErrPublishUnroutable. Implica confirms,
// porque o retorno só chega junto do ack.
func WithMandatory() ProducerOption {
	return func(c *producerConfig) { c.confirms, c.mandatory = true, true }
}

// WithConfirmTimeout muda a espera pelo ack (padrão DefaultConfirmTimeout). Implica confirms.
func WithConfirmTimeout(d time.Duration) ProducerOption {
	return func(c *producerConfig) {
		c.confirms = true
		if d > 0 {
			c.timeout = d
		}
	}
}

func newProducerConfig(opts []ProducerOption) producerConfig {
	cfg := producerConfig{timeout: DefaultConfirmTimeout}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}

// deferredConfirm é o que o produtor usa de *amqp.DeferredConfirmation. A interface existe para os testes.
type deferredConfirm interface {
	WaitContext(ctx context.Context) (bool, error)
}

// amqpConfirmChan é o que o modo confirm precisa de um canal. realChan (canal real) e os falsos dos testes implementam.
type amqpConfirmChan interface {
	Confirm(noWait bool) error
	NotifyReturn(c chan amqp.Return) chan amqp.Return
	PublishDeferred(ctx context.Context, exchange string, mandatory bool, msg amqp.Publishing) (deferredConfirm, error)
}

// realChan adapta *amqp.Channel ao amqpChan e ao amqpConfirmChan.
type realChan struct{ *amqp.Channel }

func (c realChan) PublishDeferred(ctx context.Context, exchange string, mandatory bool, msg amqp.Publishing) (deferredConfirm, error) {
	d, err := c.Channel.PublishWithDeferredConfirmWithContext(ctx, exchange, "", mandatory, false, msg)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// returnedMessages guarda os ids das mensagens que o broker devolveu (mandatory sem rota) até o publicador conferir.
// O basic.return chega antes do ack da mesma mensagem e o amqp091 o entrega no canal de devoluções antes de processar
// o ack. Por isso o publicador, ao receber o ack, esvazia o canal de devoluções na hora (sem goroutine no meio, que
// poderia atrasar a leitura e deixar a devolução passar despercebida).
type returnedMessages struct {
	mu sync.Mutex
	ch chan amqp.Return // devoluções do canal atual
	m  map[string]time.Time
}

const (
	returnedTTL    = time.Minute
	returnedBuffer = 1024
)

// reset liga as devoluções de um canal novo.
func (r *returnedMessages) reset(ch chan amqp.Return) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ch = ch
}

// takeAfterAck esvazia o canal de devoluções e diz se a mensagem id foi devolvida (esquecendo a marca).
func (r *returnedMessages) takeAfterAck(id string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]time.Time{}
	}
	for k, at := range r.m { // marcas que ninguém veio conferir (publicador que desistiu por timeout)
		if now.Sub(at) > returnedTTL {
			delete(r.m, k)
		}
	}
drain:
	for r.ch != nil {
		select {
		case ret, ok := <-r.ch:
			if !ok {
				break drain
			}
			logrus.WithFields(logrus.Fields{"exchange": ret.Exchange, "reply": ret.ReplyText}).
				Warn("RabbitMQ: mensagem devolvida pelo broker (sem fila ligada)")
			r.m[ret.MessageId] = now
		default:
			break drain
		}
	}
	_, ok := r.m[id]
	delete(r.m, id)
	return ok
}

// setupConfirm põe o canal recém-aberto em modo confirm e passa a guardar as devoluções. Chamado pelo link a cada canal
// novo, inclusive depois de uma reconexão (com o l.mu do link já tomado).
func (l *amqpProducerLink) setupConfirm(ch amqpChan) error {
	cc, ok := ch.(amqpConfirmChan)
	if !ok {
		return errors.New("rabbitmq: channel does not support publisher confirms")
	}
	if err := cc.Confirm(false); err != nil {
		return err
	}
	l.returned.reset(cc.NotifyReturn(make(chan amqp.Return, returnedBuffer)))
	l.declared = map[string]struct{}{} // canal novo: as exchanges precisam ser declaradas de novo
	return nil
}

// ensureExchange declara a exchange uma vez por canal. O ExchangeDeclare é uma chamada RPC no mesmo canal e não pode
// andar junto com uma publicação de outra goroutine (os frames se misturam e o broker fecha o canal com 505); por isso
// a declaração toma o lock de escrita e as publicações o de leitura.
func (l *amqpProducerLink) ensureExchange(ch amqpChan, topicID string) error {
	l.mu.Lock()
	_, done := l.declared[topicID]
	l.mu.Unlock()
	if done {
		return nil
	}
	l.io.Lock()
	defer l.io.Unlock()
	if err := amqpDeclareTopicExchange(ch, topicID); err != nil {
		return err
	}
	l.mu.Lock()
	if l.ch == ch { // o canal pode ter sido trocado enquanto declarava
		l.declared[topicID] = struct{}{}
	}
	l.mu.Unlock()
	return nil
}

// publishConfirmed declara a exchange (uma vez por canal), publica no canal já em modo confirm e espera o ack. O erro
// de publicação (canal fechado etc.) volta como está, para o laço de tentativas do produtor decidir; os resultados do
// broker voltam como os Err* acima.
func (l *amqpProducerLink) publishConfirmed(ctx context.Context, ch amqpChan, topicID string, msg amqp.Publishing) error {
	cc, ok := ch.(amqpConfirmChan)
	if !ok {
		return errors.New("rabbitmq: channel does not support publisher confirms")
	}
	if err := l.ensureExchange(ch, topicID); err != nil {
		return err
	}

	l.io.RLock() // publicações simultâneas são seguras entre si; só a declaração é exclusiva
	d, err := cc.PublishDeferred(ctx, topicID, l.mandatory, msg)
	l.io.RUnlock()
	if err != nil {
		return err
	}

	waitCtx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	acked, err := d.WaitContext(waitCtx)
	if err != nil {
		return ErrPublishNotConfirmed
	}
	if !acked {
		return ErrPublishNacked
	}
	if l.mandatory && l.returned.takeAfterAck(msg.MessageId, time.Now()) {
		return ErrPublishUnroutable
	}
	return nil
}
