package grok

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

// ---- falsos com suporte a confirms ----

type cfBehavior int

const (
	cfAck cfBehavior = iota
	cfNack
	cfHang      // o broker nunca responde
	cfReturnAck // devolve a mensagem (sem rota) e depois dá o ack
)

type fakeDeferred struct {
	ack  bool
	hang bool
}

func (d fakeDeferred) WaitContext(ctx context.Context) (bool, error) {
	if d.hang {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return d.ack, nil
}

type cfChan struct {
	mu         sync.Mutex
	closed     bool
	returns    chan amqp.Return
	confirms   int
	plain      int
	deferred   int
	mandatory  []bool
	behavior   cfBehavior
	retOnClose bool
}

func (c *cfChan) IsClosed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closed }
func (c *cfChan) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		if c.returns != nil {
			close(c.returns)
		}
	}
	return nil
}
func (c *cfChan) ExchangeDeclare(string, string, bool, bool, bool, bool, amqp.Table) error {
	if c.IsClosed() {
		return amqp.ErrClosed
	}
	return nil
}
func (c *cfChan) Publish(string, string, bool, bool, amqp.Publishing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plain++
	return nil
}
func (c *cfChan) Confirm(bool) error { c.mu.Lock(); defer c.mu.Unlock(); c.confirms++; return nil }
func (c *cfChan) NotifyReturn(ch chan amqp.Return) chan amqp.Return {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.returns = ch
	return ch
}
func (c *cfChan) PublishDeferred(_ context.Context, ex string, mandatory bool, msg amqp.Publishing) (deferredConfirm, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, amqp.ErrClosed
	}
	c.deferred++
	c.mandatory = append(c.mandatory, mandatory)
	switch c.behavior {
	case cfNack:
		return fakeDeferred{ack: false}, nil
	case cfHang:
		return fakeDeferred{hang: true}, nil
	case cfReturnAck:
		c.returns <- amqp.Return{Exchange: ex, MessageId: msg.MessageId, ReplyText: "NO_ROUTE"}
		time.Sleep(20 * time.Millisecond) // o basic.return chega antes do ack
	}
	return fakeDeferred{ack: true}, nil
}

type cfConn struct {
	mu       sync.Mutex
	closed   bool
	channels []*cfChan
	behavior cfBehavior
}

func (c *cfConn) IsClosed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closed }
func (c *cfConn) Close() error   { c.mu.Lock(); defer c.mu.Unlock(); c.closed = true; return nil }
func (c *cfConn) Channel() (amqpChan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := &cfChan{behavior: c.behavior}
	c.channels = append(c.channels, ch)
	return ch, nil
}
func (c *cfConn) last() *cfChan {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channels[len(c.channels)-1]
}

func cfProducer(behavior cfBehavior, opts ...ProducerOption) (*MessageBrokerProducer, *cfConn) {
	conn := &cfConn{behavior: behavior}
	dial := func(string) (amqpConn, error) { return conn, nil }
	return &MessageBrokerProducer{amqp: newAMQPProducerLinkWithConfig("amqp://fake", dial, newProducerConfig(opts))}, conn
}

func pub(p *MessageBrokerProducer) error {
	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	return err
}

// ---- testes ----

// Sem opções o produtor é o de sempre: publica sem confirmação e não mexe no modo do canal.
func TestConfirms_DesligadoPorPadrao(t *testing.T) {
	p, conn := cfProducer(cfAck)
	assert.NoError(t, pub(p))
	ch := conn.last()
	assert.Equal(t, 0, ch.confirms, "canal não entra em modo confirm")
	assert.Equal(t, 1, ch.plain)
	assert.Equal(t, 0, ch.deferred)
}

func TestConfirms_EsperaOAckDoBroker(t *testing.T) {
	p, conn := cfProducer(cfAck, WithPublisherConfirms())
	assert.NoError(t, pub(p))
	assert.NoError(t, pub(p))
	ch := conn.last()
	assert.Equal(t, 1, ch.confirms, "modo confirm ligado uma vez por canal")
	assert.Equal(t, 2, ch.deferred)
	assert.Equal(t, 0, ch.plain, "com confirms não usa o Publish simples")
	assert.Equal(t, []bool{false, false}, ch.mandatory, "sem WithMandatory, mandatory fica desligado")
}

func TestConfirms_NackVoltaErro(t *testing.T) {
	p, _ := cfProducer(cfNack, WithPublisherConfirms())
	assert.ErrorIs(t, pub(p), ErrPublishNacked)
}

func TestConfirms_SemRespostaVoltaTimeout(t *testing.T) {
	p, _ := cfProducer(cfHang, WithConfirmTimeout(50*time.Millisecond))
	start := time.Now()
	assert.ErrorIs(t, pub(p), ErrPublishNotConfirmed)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestMandatory_SemRotaVoltaErro(t *testing.T) {
	p, conn := cfProducer(cfReturnAck, WithMandatory())
	assert.ErrorIs(t, pub(p), ErrPublishUnroutable)
	assert.Equal(t, []bool{true}, conn.last().mandatory)
}

func TestMandatory_ComRotaPublicaNormalmente(t *testing.T) {
	p, conn := cfProducer(cfAck, WithMandatory())
	assert.NoError(t, pub(p))
	assert.Equal(t, []bool{true}, conn.last().mandatory)
}

// A devolução de uma mensagem não contamina a seguinte.
func TestMandatory_DevolucaoNaoVazaParaOutraMensagem(t *testing.T) {
	p, conn := cfProducer(cfReturnAck, WithMandatory())
	assert.ErrorIs(t, pub(p), ErrPublishUnroutable)
	conn.last().mu.Lock()
	conn.last().behavior = cfAck
	conn.last().mu.Unlock()
	assert.NoError(t, pub(p))
}

func TestOpcoes(t *testing.T) {
	assert.False(t, newProducerConfig(nil).confirms)
	assert.True(t, newProducerConfig([]ProducerOption{WithPublisherConfirms()}).confirms)
	m := newProducerConfig([]ProducerOption{WithMandatory()})
	assert.True(t, m.confirms && m.mandatory, "mandatory implica confirms")
	c := newProducerConfig([]ProducerOption{WithConfirmTimeout(3 * time.Second)})
	assert.True(t, c.confirms)
	assert.Equal(t, 3*time.Second, c.timeout)
	assert.Equal(t, DefaultConfirmTimeout, newProducerConfig([]ProducerOption{WithPublisherConfirms(), nil}).timeout)
}

// Depois de reconectar, o canal novo volta a entrar em modo confirm.
func TestConfirms_CanalNovoTambemEmModoConfirm(t *testing.T) {
	p, conn := cfProducer(cfAck, WithPublisherConfirms())
	assert.NoError(t, pub(p))
	first := conn.last()
	_ = first.Close() // o canal cai
	assert.NoError(t, pub(p))
	second := conn.last()
	assert.NotSame(t, first, second)
	assert.Equal(t, 1, second.confirms)
	assert.Equal(t, 1, second.deferred)
}

func TestConfirms_PublicacoesConcorrentes(t *testing.T) {
	p, _ := cfProducer(cfAck, WithMandatory())
	var ok int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if pub(p) == nil {
				atomic.AddInt32(&ok, 1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(50), ok)
}
