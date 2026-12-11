package grok

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

// ---- falsos ----

type fakeChan struct {
	mu         sync.Mutex
	closed     bool
	publishErr error // devolvido (uma vez) pelo próximo Publish
	declareErr error
	published  int
}

func (c *fakeChan) IsClosed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closed }
func (c *fakeChan) Close() error   { c.mu.Lock(); defer c.mu.Unlock(); c.closed = true; return nil }
func (c *fakeChan) ExchangeDeclare(string, string, bool, bool, bool, bool, amqp.Table) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return amqp.ErrClosed
	}
	return c.declareErr
}
func (c *fakeChan) Publish(string, string, bool, bool, amqp.Publishing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return amqp.ErrClosed
	}
	if c.publishErr != nil {
		err := c.publishErr
		c.publishErr = nil
		c.closed = true // erro do broker fecha o canal
		return err
	}
	c.published++
	return nil
}

type fakeConn struct {
	mu       sync.Mutex
	closed   bool
	channels []*fakeChan
	chanErr  error
}

func (c *fakeConn) IsClosed() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.closed }
func (c *fakeConn) Close() error   { c.mu.Lock(); defer c.mu.Unlock(); c.closed = true; return nil }
func (c *fakeConn) Channel() (amqpChan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chanErr != nil {
		return nil, c.chanErr
	}
	ch := &fakeChan{}
	c.channels = append(c.channels, ch)
	return ch, nil
}
func (c *fakeConn) last() *fakeChan {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channels[len(c.channels)-1]
}

type fakeBroker struct {
	mu      sync.Mutex
	conns   []*fakeConn
	dials   int32
	dialErr error
}

func (b *fakeBroker) dial(string) (amqpConn, error) {
	atomic.AddInt32(&b.dials, 1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dialErr != nil {
		return nil, b.dialErr
	}
	c := &fakeConn{}
	b.conns = append(b.conns, c)
	return c, nil
}
func (b *fakeBroker) lastConn() *fakeConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conns[len(b.conns)-1]
}

func newTestProducer(b *fakeBroker) *MessageBrokerProducer {
	return &MessageBrokerProducer{amqp: newAMQPProducerLink("amqp://fake", b.dial)}
}

// ---- testes ----

func TestIsAMQPClosedErr(t *testing.T) {
	assert.True(t, isAMQPClosedErr(amqp.ErrClosed))
	assert.True(t, isAMQPClosedErr(fmt.Errorf("x: %w", amqp.ErrClosed)))
	assert.True(t, isAMQPClosedErr(&amqp.Error{Code: amqp.ConnectionForced, Server: true}))
	assert.True(t, isAMQPClosedErr(&amqp.Error{Code: amqp.PreconditionFailed, Server: true}))
	assert.False(t, isAMQPClosedErr(nil))
	assert.False(t, isAMQPClosedErr(errors.New("json")))
	assert.False(t, isAMQPClosedErr(&amqp.Error{Code: amqp.NotFound}))
}

func TestPublish_ReusesOpenChannel(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	for i := 0; i < 3; i++ {
		_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
		assert.NoError(t, err)
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&b.dials), "uma conexão só")
	assert.Equal(t, 3, b.lastConn().last().published)
}

// O caso do HML: a conexão cai depois do boot e o produtor tem de se recuperar sozinho.
func TestPublish_ReconnectsAfterConnectionDropped(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.NoError(t, err)

	// RabbitMQ/rede derruba a conexão
	first := b.lastConn()
	_ = first.Close()
	first.last().Close()

	_, err = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.NoError(t, err, "tem de reconectar e publicar")
	assert.Equal(t, int32(2), atomic.LoadInt32(&b.dials), "redial da conexão")
	assert.Equal(t, 1, b.lastConn().last().published)
}

// Só o canal fecha (exceção do broker): reaproveita a conexão e abre outro canal.
func TestPublish_ReopensChannelOnSameConnection(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	b.lastConn().last().Close()

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.NoError(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&b.dials), "mesma conexão")
	assert.Len(t, b.lastConn().channels, 2, "canal novo")
}

// O canal aparece aberto mas o broker o fecha no publish (504): uma nova tentativa com canal novo resolve.
func TestPublish_RetriesOnceWhenChannelClosesDuringPublish(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	b.lastConn().last().publishErr = amqp.ErrClosed

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.NoError(t, err)
	assert.Len(t, b.lastConn().channels, 2)
	assert.Equal(t, 1, b.lastConn().last().published)
}

// Broker fora do ar: devolve erro (sem panic) e volta a funcionar quando ele volta.
func TestPublish_BrokerDownReturnsErrorWithoutPanicAndRecovers(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	b.lastConn().Close()
	b.lastConn().last().Close()

	b.mu.Lock()
	b.dialErr = errors.New("connection refused")
	b.mu.Unlock()

	assert.NotPanics(t, func() {
		_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
		assert.Error(t, err)
	})

	b.mu.Lock()
	b.dialErr = nil
	b.mu.Unlock()

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.NoError(t, err, "broker voltou: o produtor se recupera sem reiniciar")
}

// Erro que não é de conexão (ex.: serialização/negócio) não deve disparar reconexão nem repetição.
func TestPublish_NonClosedErrorIsNotRetried(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)

	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	ch := b.lastConn().last()
	ch.declareErr = errors.New("algum erro de negócio")

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.Error(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&b.dials))
	assert.Len(t, b.lastConn().channels, 1)
}

// Falha persistente do broker: no máximo 2 tentativas, sem laço infinito.
func TestPublish_PersistentClosedErrorStopsAfterTwoAttempts(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)
	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)

	b.lastConn().chanErr = amqp.ErrClosed // não consegue abrir canal novo
	b.lastConn().last().Close()

	_, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)
	assert.Error(t, err)
}

func TestPublish_ConcurrentPublishesAndReconnect(t *testing.T) {
	b := &fakeBroker{}
	p := newTestProducer(b)
	_, _ = p.publishAMQP(context.Background(), "t", []byte(`{}`), nil)

	// derruba a conexão e dispara 50 publicações concorrentes
	b.lastConn().Close()
	b.lastConn().last().Close()

	var wg sync.WaitGroup
	var fails int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.publishAMQP(context.Background(), "t", []byte(`{}`), nil); err != nil {
				atomic.AddInt32(&fails, 1)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(0), atomic.LoadInt32(&fails))
	assert.Equal(t, int32(2), atomic.LoadInt32(&b.dials), "um único redial, mesmo com publicações concorrentes")
}
