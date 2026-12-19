package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/contbank/grok/telemetria"
	"github.com/sirupsen/logrus"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/sns"
	amqp "github.com/rabbitmq/amqp091-go"
)

// MessageBrokerProducer ...
type MessageBrokerProducer struct {
	snsSvc *sns.SNS

	// Presente só quando NewMessageBrokerProducer detecta sessão em modo RabbitMQ (ver rabbitmq.go). Refaz a conexão e
	// o canal sozinho quando fecham (ver rabbitmq_reconnect.go).
	amqp *amqpProducerLink
}

// NewMessageBrokerProducer cria o produtor. As opções (WithPublisherConfirms, WithMandatory, WithConfirmTimeout) são
// opcionais, só valem para RabbitMQ e, sem elas, o comportamento é o de sempre (publicação sem confirmação).
func NewMessageBrokerProducer(s *session.Session, opts ...ProducerOption) *MessageBrokerProducer {
	if endpoint, ok := isAMQPEndpoint(s); ok {
		link := newAMQPProducerLinkWithConfig(endpoint, dialAMQP, newProducerConfig(opts))
		// falha de conexão no boot segue sendo fatal (igual a mongo.go/redis.go); depois do boot, reconecta sozinho
		if _, err := link.channel(); err != nil {
			logrus.WithError(err).Panic("error connecting to RabbitMQ")
		}
		return &MessageBrokerProducer{amqp: link}
	}

	snsSvc := sns.New(s)
	return &MessageBrokerProducer{snsSvc: snsSvc}
}

// Publish envia a mensagem. attributes é opcional (compatível com 2 ou 3 argumentos).
func (p *MessageBrokerProducer) Publish(topicID string, data interface{}, attributes ...map[string]string) (string, error) {
	var attrs map[string]string
	if len(attributes) > 0 {
		attrs = attributes[0]
	}
	return p.PublishWithAttributes(topicID, data, attrs)
}

// PublishMany ...
func (p *MessageBrokerProducer) PublishMany(topics []string, data interface{}) (map[string]string, map[string]error) {
	publishErrors := make(map[string]error, len(topics))
	publishOk := make(map[string]string, len(topics))

	for _, topicName := range topics {
		messageId, err := p.Publish(topicName, data, nil)
		if err != nil {
			publishErrors[topicName] = err
			logrus.WithError(err).
				Errorf("failed to send message to %s - send card event", topicName)
			break
		}
		logrus.Infof("sent card event to %s. message id %s", topicName, messageId)
		publishOk[topicName] = messageId
	}

	return publishOk, publishErrors
}

// PublishWihAttribrutes ...
func (p *MessageBrokerProducer) PublishWithAttributes(topicID string, data interface{}, attributes map[string]string) (string, error) {
	return p.PublishWithAttributesContext(context.Background(), topicID, data, attributes)
}

// PublishContext é o Publish que leva o contexto: com um trace aberto em ctx, publica o span PRODUCER e manda o
// traceparent nos headers (RabbitMQ), para o consumidor continuar o mesmo trace. Sem trace, igual ao Publish.
func (p *MessageBrokerProducer) PublishContext(ctx context.Context, topicID string, data interface{}, attributes ...map[string]string) (string, error) {
	var attrs map[string]string
	if len(attributes) > 0 {
		attrs = attributes[0]
	}
	return p.PublishWithAttributesContext(ctx, topicID, data, attrs)
}

// PublishWithAttributesContext é o PublishWithAttributes que leva o contexto (ver PublishContext).
func (p *MessageBrokerProducer) PublishWithAttributesContext(ctx context.Context, topicID string, data interface{}, attributes map[string]string) (string, error) {
	body, err := json.Marshal(data)

	if err != nil {
		return "", err
	}

	if p.amqp != nil {
		return p.publishAMQP(ctx, topicID, body, attributes)
	}

	topic, err := createTopicIfNotExists(p.snsSvc, topicID, attributes)

	if err != nil {
		return "", err
	}

	message := string(body)

	snsPublishInput := &sns.PublishInput{
		Message:  &message,
		TopicArn: topic,
	}

	if len(attributes) != 0 {
		if value, ok := attributes["Fifo"]; ok {
			fifo, err := strconv.ParseBool(value)
			if err != nil {
				return "", err
			}
			if fifo {
				if value, ok := attributes["MessageGroupID"]; ok {
					snsPublishInput.MessageAttributes = make(map[string]*sns.MessageAttributeValue)
					snsPublishInput.MessageAttributes["MessageGroupId"] = &sns.MessageAttributeValue{
						DataType:    aws.String("String"),
						StringValue: aws.String(value),
					}
					snsPublishInput.MessageGroupId = &value
				}
				if value, ok := attributes["MessageDeduplicationID"]; ok {
					snsPublishInput.MessageAttributes = make(map[string]*sns.MessageAttributeValue)
					snsPublishInput.MessageAttributes["MessageDeduplicationId"] = &sns.MessageAttributeValue{
						DataType:    aws.String("String"),
						StringValue: aws.String(value),
					}
					snsPublishInput.MessageDeduplicationId = &value
				}
			}
		}
	}

	output, err := p.snsSvc.Publish(snsPublishInput)
	if err != nil {
		return "", err
	}

	return *output.MessageId, nil

}

// publishAMQP é o equivalente RabbitMQ de PublishWithAttributes: exchange fanout por tópico (auto-declarado,
// igual ao createTopicIfNotExists do SNS acima), mensagem persistida em disco (DeliveryMode: Persistent)
// pra não perder mensagem se o broker reiniciar.
//
// Limitação conhecida e documentada (ver /doc/grok-migracao.md §2.1, item 4): os atributos FIFO do SNS
// (MessageGroupID/MessageDeduplicationID) não têm equivalente 1:1 no RabbitMQ e são ignorados aqui — a
// ordem dentro de uma única fila já é garantida nativamente pelo RabbitMQ, mas deduplicação por grupo não
// é implementada. Se algum serviço migrado depender de deduplicação FIFO de verdade, isso precisa de
// desenho específico antes de migrar aquele fluxo.
func (p *MessageBrokerProducer) publishAMQP(ctx context.Context, topicID string, body []byte, attributes map[string]string) (string, error) {
	messageID := amqpNewMessageID()

	msg := amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    messageID,
		Body:         body,
	}

	// só dentro de um trace já aberto: publicação sem contexto não cria span solto
	fim := func(error) {}
	if telemetria.ComTrace(ctx) {
		_, fim = telemetria.Publicando(ctx, topicID, "", &msg)
	}

	// Duas tentativas: se o canal/conexão estiver fechado, refaz e tenta de novo uma vez. Outros erros voltam direto.
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var ch amqpChan
		ch, err = p.amqp.channel()
		if err != nil {
			break
		}

		if p.amqp.confirms {
			// canal próprio em modo confirm: só volta com sucesso depois do ack do broker
			err = p.amqp.publishConfirmed(ctx, ch, topicID, msg)
		} else if err = amqpDeclareTopicExchange(ch, topicID); err == nil {
			err = ch.Publish(
				topicID, // exchange
				"",      // routing key (fanout ignora)
				false,   // mandatory
				false,   // immediate
				msg,
			)
		}
		if err == nil {
			break
		}

		if !isAMQPClosedErr(err) {
			break
		}
		logrus.WithError(err).Warnf("RabbitMQ: canal fechado ao publicar em %s; reconectando", topicID)
		p.amqp.invalidate(ch)
	}
	fim(err)
	if err != nil {
		return "", err
	}

	return messageID, nil
}

func createTopicIfNotExists(snsSvc *sns.SNS, id string, attributes map[string]string) (*string, error) {
	var topicArn *string
	snsName := id
	snsAttributes := map[string]*string{}
	if value, ok := attributes["Fifo"]; ok {
		fifo, err := strconv.ParseBool(value)
		if err != nil {
			return nil, err
		}

		snsAttributes["FifoTopic"] = &value
		snsAttributes["ContentBasedDeduplication"] = &value
		if fifo {
			snsName = fmt.Sprintf("%s.fifo", snsName)
		}
	}

	allTopics, err := snsSvc.ListTopics(&sns.ListTopicsInput{})
	if err != nil {
		return nil, err
	}

	for _, t := range allTopics.Topics {
		splitTopic := strings.Split(*t.TopicArn, ":")
		strTopic := splitTopic[len(splitTopic)-1]
		if strings.Compare(strTopic, snsName) == 0 {
			topicArn = t.TopicArn
			break
		}
	}

	if topicArn != nil {
		return topicArn, nil
	}

	topic, err := snsSvc.CreateTopic(&sns.CreateTopicInput{
		Name:       aws.String(snsName),
		Attributes: snsAttributes,
	})

	if err != nil {
		return nil, err
	}

	return topic.TopicArn, nil
}
