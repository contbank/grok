package grok

import (
	"context"
	"os"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Publisher confirms e mandatory contra um RabbitMQ real. Sem GROK_RABBITMQ_TEST_URL (ex.: amqp://guest:guest@localhost:5672/)
// o teste é ignorado.

func rabbitURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("GROK_RABBITMQ_TEST_URL")
	if u == "" {
		t.Skip("GROK_RABBITMQ_TEST_URL não definida: teste de integração com RabbitMQ ignorado")
	}
	return u
}

func realProducer(t *testing.T, opts ...ProducerOption) *MessageBrokerProducer {
	t.Helper()
	link := newAMQPProducerLinkWithConfig(rabbitURL(t), dialAMQP, newProducerConfig(opts))
	_, err := link.channel()
	require.NoError(t, err)
	return &MessageBrokerProducer{amqp: link}
}

func bindQueue(t *testing.T, exchange string) (*amqp.Channel, string) {
	t.Helper()
	conn, err := amqp.Dial(rabbitURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare(exchange, "fanout", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "", exchange, false, nil))
	return ch, q.Name
}

func TestRabbitReal_ConfirmsEntregaEConfirma(t *testing.T) {
	ex := "grok_confirms_ok_" + amqpNewMessageID()
	ch, q := bindQueue(t, ex)
	p := realProducer(t, WithPublisherConfirms())
	id, err := p.publishAMQP(context.Background(), ex, []byte(`{"a":1}`), nil)
	require.NoError(t, err)
	msg, ok, err := ch.Get(q, true)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, id, msg.MessageId)
	assert.Equal(t, `{"a":1}`, string(msg.Body))
}

// Sem fila ligada: o produtor comum não sabe (descarta em silêncio); com mandatory volta o erro.
func TestRabbitReal_MandatorySemFila(t *testing.T) {
	ex := "grok_confirms_noroute_" + amqpNewMessageID()

	plain := realProducer(t)
	_, err := plain.publishAMQP(context.Background(), ex, []byte(`{}`), nil)
	assert.NoError(t, err, "sem opções o comportamento antigo (descarta sem avisar) continua")

	confirms := realProducer(t, WithPublisherConfirms())
	_, err = confirms.publishAMQP(context.Background(), ex+"b", []byte(`{}`), nil)
	assert.NoError(t, err, "só confirms: o broker confirma mesmo sem fila")

	mand := realProducer(t, WithMandatory())
	_, err = mand.publishAMQP(context.Background(), ex+"c", []byte(`{}`), nil)
	assert.ErrorIs(t, err, ErrPublishUnroutable)

	// depois de ligar uma fila, o mesmo produtor publica sem erro (a devolução não ficou presa)
	ch, q := bindQueue(t, ex+"c")
	_, err = mand.publishAMQP(context.Background(), ex+"c", []byte(`{}`), nil)
	assert.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	_, ok, _ := ch.Get(q, true)
	assert.True(t, ok)
}

func TestRabbitReal_ConfirmsEmRajada(t *testing.T) {
	ex := "grok_confirms_burst_" + amqpNewMessageID()
	ch, q := bindQueue(t, ex)
	p := realProducer(t, WithMandatory())
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		go func() { _, err := p.publishAMQP(context.Background(), ex, []byte(`{}`), nil); errs <- err }()
	}
	for i := 0; i < 200; i++ {
		require.NoError(t, <-errs)
	}
	n := 0
	for {
		_, ok, _ := ch.Get(q, true)
		if !ok {
			break
		}
		n++
	}
	assert.Equal(t, 200, n)
}

// Derrubar a conexão e publicar de novo: o canal novo entra em modo confirm e volta a confirmar.
func TestRabbitReal_ReconectaEmModoConfirm(t *testing.T) {
	ex := "grok_confirms_reconnect_" + amqpNewMessageID()
	bindQueue(t, ex)
	p := realProducer(t, WithMandatory())
	_, err := p.publishAMQP(context.Background(), ex, []byte(`{}`), nil)
	require.NoError(t, err)
	p.amqp.mu.Lock()
	_ = p.amqp.conn.Close()
	p.amqp.mu.Unlock()
	_, err = p.publishAMQP(context.Background(), ex, []byte(`{}`), nil)
	assert.NoError(t, err)
}
