package grok

import (
	"errors"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/sirupsen/logrus"
)

// O produtor RabbitMQ abria UMA conexão e UM canal no boot e nunca os refazia: se a conexão caía (rede, reinício do
// broker, heartbeat) ou um erro do broker fechava o canal, todo Publish seguinte falhava com
// "Exception (504) channel/connection is not open" para sempre, e o processo continuava "saudável" para o Kubernetes.
// Em 10/12/2026 isso deixou o celcoin-event-proxy do HML devolvendo 500 aos webhooks da Celcoin por ~14 h.
//
// amqpProducerLink guarda a conexão e o canal do produtor e os refaz sob demanda, sem panic.

// amqpChan é o que o produtor usa de um canal AMQP (*amqp.Channel satisfaz). A interface existe para os testes.
type amqpChan interface {
	IsClosed() bool
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp.Table) error
	Publish(exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
	Close() error
}

// amqpConn é o que o produtor usa de uma conexão AMQP. A interface existe para os testes.
type amqpConn interface {
	IsClosed() bool
	Channel() (amqpChan, error)
	Close() error
}

// realAMQPConn adapta *amqp.Connection a amqpConn.
type realAMQPConn struct{ *amqp.Connection }

func (c realAMQPConn) Channel() (amqpChan, error) {
	ch, err := c.Connection.Channel()
	if err != nil {
		return nil, err
	}
	return realChan{ch}, nil
}

func dialAMQP(url string) (amqpConn, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	return realAMQPConn{conn}, nil
}

// isAMQPClosedErr diz se o erro indica conexão/canal fechado: amqp.ErrClosed (504) ou fechamento iniciado pelo
// servidor (conexão forçada, falha de pré-condição, canal fechado por exceção).
func isAMQPClosedErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, amqp.ErrClosed) {
		return true
	}
	var amqpErr *amqp.Error
	if errors.As(err, &amqpErr) {
		return amqpErr.Code == amqp.ChannelError || amqpErr.Server
	}
	return false
}

// amqpProducerLink mantém a conexão e o canal do produtor e os refaz quando fecham.
type amqpProducerLink struct {
	url  string
	dial func(url string) (amqpConn, error)

	// Publisher confirms e mandatory (opcionais, ver rabbitmq_confirms.go). Com confirms ligado, o canal do link é
	// aberto em modo confirm: o link é próprio deste produtor, então o modo não afeta nenhum outro canal.
	confirms  bool
	mandatory bool
	timeout   time.Duration
	returned  returnedMessages
	io        sync.RWMutex        // declaração da exchange (exclusiva) × publicações (compartilhada), só no modo confirm
	declared  map[string]struct{} // exchanges já declaradas no canal atual (modo confirm)

	mu   sync.Mutex
	conn amqpConn
	ch   amqpChan
}

func newAMQPProducerLink(url string, dial func(string) (amqpConn, error)) *amqpProducerLink {
	return &amqpProducerLink{url: url, dial: dial, timeout: DefaultConfirmTimeout}
}

func newAMQPProducerLinkWithConfig(url string, dial func(string) (amqpConn, error), cfg producerConfig) *amqpProducerLink {
	l := newAMQPProducerLink(url, dial)
	l.confirms, l.mandatory, l.timeout = cfg.confirms, cfg.mandatory, cfg.timeout
	return l
}

// channel devolve um canal aberto, reconectando (conexão e/ou canal) se preciso. Nunca dá panic: devolve o erro.
func (l *amqpProducerLink) channel() (amqpChan, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ch != nil && !l.ch.IsClosed() {
		return l.ch, nil
	}

	if l.conn == nil || l.conn.IsClosed() {
		if l.conn != nil {
			_ = l.conn.Close()
		}
		l.conn, l.ch = nil, nil

		logrus.Warn("RabbitMQ: reabrindo a conexão do produtor")
		conn, err := l.dial(l.url)
		if err != nil {
			return nil, err
		}
		l.conn = conn
	}

	ch, err := l.conn.Channel()
	if err != nil {
		// conexão aparentemente aberta mas sem conseguir abrir canal: descarta para a próxima chamada redialar
		_ = l.conn.Close()
		l.conn, l.ch = nil, nil
		return nil, err
	}
	if l.confirms {
		if err := l.setupConfirm(ch); err != nil {
			_ = ch.Close()
			return nil, err
		}
	}
	l.ch = ch

	logrus.Info("RabbitMQ: canal do produtor aberto")
	return l.ch, nil
}

// invalidate marca o canal informado como inutilizável (se ainda for o atual), para a próxima chamada refazê-lo.
func (l *amqpProducerLink) invalidate(bad amqpChan) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ch != nil && l.ch == bad {
		_ = l.ch.Close()
		l.ch = nil
	}
}
