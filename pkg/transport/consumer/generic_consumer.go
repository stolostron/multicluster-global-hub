// Copyright (c) 2023 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	kafka_confluent "github.com/cloudevents/sdk-go/protocol/kafka_confluent/v2"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/client"
	cectx "github.com/cloudevents/sdk-go/v2/context"
	ceprotocol "github.com/cloudevents/sdk-go/v2/protocol"
	"github.com/cloudevents/sdk-go/v2/protocol/gochan"
	"github.com/confluentinc/confluent-kafka-go/v2/kafka"

	"github.com/stolostron/multicluster-global-hub/pkg/database"
	"github.com/stolostron/multicluster-global-hub/pkg/database/models"
	"github.com/stolostron/multicluster-global-hub/pkg/enum"
	"github.com/stolostron/multicluster-global-hub/pkg/logger"
	"github.com/stolostron/multicluster-global-hub/pkg/transport"
	"github.com/stolostron/multicluster-global-hub/pkg/transport/config"
	"github.com/stolostron/multicluster-global-hub/pkg/transport/identity"
	"github.com/stolostron/multicluster-global-hub/pkg/transport/utils"
)

const receivedMessageLog = "received message"

type GenericConsumer struct {
	assembler            *messageAssembler
	eventChan            chan *cloudevents.Event
	enableDatabaseOffset bool
	isManager            bool
	statusTopicPattern   string

	consumerCtx     context.Context
	consumerCancel  context.CancelFunc
	client          cloudevents.Client
	migrationClient cloudevents.Client
	migrationCancel context.CancelFunc
	kafkaConsumer   *kafka.Consumer

	generation uint64
	onStop     func()

	mutex sync.Mutex

	// topicMetadataRefreshInterval reflects the topic.metadata.refresh.interval.ms and
	// metadata.max.age.ms settings in the consumer config.
	// the default value is 5 mins in Kafka, we set it to 1 min in order to quickly
	// respond to topic changes for the global hub manager only.
	// the global hub manager consumes from topics created dynamically when importing the managed cluster.
	topicMetadataRefreshInterval int
}

type GenericConsumeOption func(*GenericConsumer) error

func EnableDatabaseOffset(enableOffset bool) GenericConsumeOption {
	return func(c *GenericConsumer) error {
		c.enableDatabaseOffset = enableOffset
		return nil
	}
}

func SetTopicMetadataRefreshInterval(interval int) GenericConsumeOption {
	return func(c *GenericConsumer) error {
		c.topicMetadataRefreshInterval = interval
		return nil
	}
}

// WithOnStop registers a callback invoked when the active consumer receiver stops
// unexpectedly (not due to an intentional Reconnect or parent context cancellation).
func WithOnStop(fn func()) GenericConsumeOption {
	return func(c *GenericConsumer) error {
		c.onStop = fn
		return nil
	}
}

func NewGenericConsumer(tranConfig *transport.TransportInternalConfig, topics []string,
	opts ...GenericConsumeOption,
) (*GenericConsumer, error) {
	c := &GenericConsumer{
		eventChan:            make(chan *cloudevents.Event),
		assembler:            newMessageAssembler(),
		enableDatabaseOffset: tranConfig.EnableDatabaseOffset,
	}
	// Apply options BEFORE initializing client
	if err := c.applyOptions(opts...); err != nil {
		return nil, err
	}
	if err := c.initClient(tranConfig, topics); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *GenericConsumer) KafkaConsumer() *kafka.Consumer {
	return c.kafkaConsumer
}

// initClient will init the consumer identity, clientProtocol, client
func (c *GenericConsumer) initClient(tranConfig *transport.TransportInternalConfig, topics []string) error {
	c.isManager = len(topics) > 0 && topics[0] == tranConfig.KafkaCredential.StatusTopic
	if c.isManager {
		c.statusTopicPattern = tranConfig.KafkaCredential.StatusTopic
	}

	consumerTopics := topics
	migrationTopics := []string(nil)
	if !c.isManager && len(topics) > 1 {
		consumerTopics = topics[:1]
		migrationTopics = topics[1:]
	}

	client, kafkaConsumer, err := c.newClient(tranConfig, consumerTopics)
	if err != nil {
		return err
	}
	c.client = client
	c.kafkaConsumer = kafkaConsumer
	c.migrationClient = nil
	if len(migrationTopics) == 0 {
		return nil
	}

	c.migrationClient, _, err = c.newClient(tranConfig, migrationTopics)
	return err
}

func (c *GenericConsumer) newClient(tranConfig *transport.TransportInternalConfig, topics []string) (
	cloudevents.Client, *kafka.Consumer, error,
) {
	var err error
	var clientProtocol interface{}
	var kafkaConsumer *kafka.Consumer

	switch tranConfig.TransportType {
	case string(transport.Kafka):
		log.Info("transport consumer with cloudevents-kafka receiver")
		kafkaConsumer, clientProtocol, err = getConfluentReceiverProtocol(tranConfig,
			topics, c.topicMetadataRefreshInterval)
		if err != nil {
			return nil, nil, err
		}
	case string(transport.Chan):
		log.Info("transport consumer with go chan receiver")
		if tranConfig.Extends == nil {
			tranConfig.Extends = make(map[string]interface{})
		}
		topic := topics[0]
		if _, found := tranConfig.Extends[topic]; !found {
			tranConfig.Extends[topic] = gochan.New()
		}
		clientProtocol = tranConfig.Extends[topic]
	default:
		return nil, nil, fmt.Errorf("transport-type - %s is not a valid option", tranConfig.TransportType)
	}

	client, err := cloudevents.NewClient(clientProtocol, client.WithPollGoroutines(1))
	if err != nil {
		return nil, nil, err
	}

	return client, kafkaConsumer, nil
}

func (c *GenericConsumer) applyOptions(opts ...GenericConsumeOption) error {
	for _, fn := range opts {
		if err := fn(c); err != nil {
			return err
		}
	}
	return nil
}

func (c *GenericConsumer) Reconnect(ctx context.Context,
	tranConfig *transport.TransportInternalConfig, topics []string,
) error {
	c.mutex.Lock()

	// Advance generation first so the cancelled previous receiver does not trigger onStop.
	c.generation++
	gen := c.generation

	// close the previous consumer
	if c.consumerCancel != nil {
		c.consumerCancel()
		c.consumerCancel = nil
	}
	if c.migrationCancel != nil {
		c.migrationCancel()
		c.migrationCancel = nil
	}

	err := c.initClient(tranConfig, topics)
	if err != nil {
		c.mutex.Unlock()
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	c.consumerCtx, c.consumerCancel = runCtx, cancel
	c.mutex.Unlock()

	consumerGroupId := tranConfig.KafkaCredential.ConsumerGroupID
	go func() {
		log.Infof("reconnect consumer: %s", consumerGroupId)
		if err := c.startGeneration(ctx, runCtx, gen); err != nil {
			log.Warnf("stop the consumer(%s): %v", consumerGroupId, err)
		}
		log.Infof("consumer stopped: %s", consumerGroupId)
	}()
	return nil
}

func (c *GenericConsumer) Start(ctx context.Context) error {
	c.mutex.Lock()
	// A Reconnect that ran before this initial Start already installed (or superseded) the receiver;
	// do not replace its cancel func or start a second concurrent receiver.
	if c.consumerCancel != nil || c.generation != 0 {
		c.mutex.Unlock()
		log.Infof("consumer receiver already started by reconnect, skip the initial start")
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	c.consumerCtx, c.consumerCancel = runCtx, cancel
	gen := c.generation
	c.mutex.Unlock()

	return c.startGeneration(ctx, runCtx, gen)
}

func (c *GenericConsumer) startGeneration(parentCtx, runCtx context.Context, gen uint64) error {
	defer func() {
		var onStop func()
		c.mutex.Lock()
		if c.generation == gen && parentCtx.Err() == nil {
			onStop = c.onStop
		}
		c.mutex.Unlock()
		if onStop != nil {
			onStop()
		}
	}()

	c.mutex.Lock()
	if c.generation != gen {
		c.mutex.Unlock()
		return nil
	}
	ceClient := c.client
	migrationClient := c.migrationClient
	enableDBOffset := c.enableDatabaseOffset
	c.mutex.Unlock()

	receiveContext := cectx.WithLogger(runCtx, logger.ZapLogger("cloudevents"))
	if enableDBOffset {
		offsets, err := getInitOffset(config.GetKafkaOwnerIdentity())
		if err != nil {
			return err
		}
		log.Infow("init consumer with database offsets", "offsets", offsets)
		if len(offsets) > 0 {
			receiveContext = kafka_confluent.WithTopicPartitionOffsets(receiveContext, offsets)
		}
	}
	// each time the consumer starts, it will only log the first message
	receivedMessage := false
	var migrationCancel context.CancelFunc
	if migrationClient != nil {
		migrationCtx, cancel := context.WithCancel(receiveContext)
		migrationCancel = cancel
		c.mutex.Lock()
		if c.generation == gen {
			c.migrationCancel = cancel
		}
		c.mutex.Unlock()
		go c.receiveMigrationEvents(migrationCtx, migrationClient)
	}
	defer func() {
		if migrationCancel != nil {
			migrationCancel()
		}
	}()
	err := ceClient.StartReceiver(receiveContext, func(ctx context.Context, event cloudevents.Event) ceprotocol.Result {
		log.Debugw(receivedMessageLog, "event.Source", event.Source(), "event.Type", enum.ShortenEventType(event.Type()))

		if !receivedMessage {
			receivedMessage = true
			log.Infow(receivedMessageLog, "topic", event.Extensions()[kafka_confluent.KafkaTopicKey],
				"partition", event.Extensions()[kafka_confluent.KafkaPartitionKey],
				"offset", event.Extensions()[kafka_confluent.KafkaOffsetKey])
		}

		chunk, isChunk := c.assembler.messageChunk(event)
		if !isChunk {
			c.publishReceivedEvent(&event)
			return ceprotocol.ResultACK
		}
		if payload := c.assembler.assemble(chunk); payload != nil {
			if err := event.SetData(cloudevents.ApplicationJSON, payload); err != nil {
				log.Errorw("failed the set the assembled data to event", "error", err)
			} else {
				c.publishReceivedEvent(&event)
			}
		}
		return ceprotocol.ResultACK
	})
	if err != nil {
		return fmt.Errorf("consumer receiver stopped with error: %w", err)
	}
	receivedMessage = false
	return nil
}

// receiveMigrationEvents keeps migration topic authorization failures isolated from
// the normal spec receiver. The migration ACL is granted dynamically before a migration starts.
func (c *GenericConsumer) receiveMigrationEvents(ctx context.Context, migrationClient cloudevents.Client) {
	for {
		err := c.startReceiver(ctx, migrationClient, newMessageAssembler())
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Warnw("migration receiver stopped with error", "error", err)
		}

		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *GenericConsumer) startReceiver(
	ctx context.Context, receiver cloudevents.Client, assembler *messageAssembler,
) error {
	return receiver.StartReceiver(ctx, func(ctx context.Context, event cloudevents.Event) ceprotocol.Result {
		log.Debugw(receivedMessageLog, "event.Source", event.Source(), "event.Type", enum.ShortenEventType(event.Type()))

		chunk, isChunk := assembler.messageChunk(event)
		if !isChunk {
			c.publishReceivedEvent(&event)
			return ceprotocol.ResultACK
		}
		if payload := assembler.assemble(chunk); payload != nil {
			if err := event.SetData(cloudevents.ApplicationJSON, payload); err != nil {
				log.Errorw("failed the set the assembled data to event", "error", err)
			} else {
				c.publishReceivedEvent(&event)
			}
		}
		return ceprotocol.ResultACK
	})
}

func (c *GenericConsumer) publishReceivedEvent(event *cloudevents.Event) {
	if c.isManager {
		identity.EnrichManagerStatusEvent(event, c.statusTopicPattern)
	}
	c.eventChan <- event
}

func (c *GenericConsumer) EventChan() chan *cloudevents.Event {
	return c.eventChan
}

func getInitOffset(kafkaClusterIdentity string) ([]kafka.TopicPartition, error) {
	db := database.GetGorm()
	var positions []models.Transport
	// TODO: clean the expired offset, maybe consider to delete the record when detach the managed hub
	err := db.
		Where("payload->>'ownerIdentity' <> ? AND payload->>'ownerIdentity' = ?", "", kafkaClusterIdentity).
		Find(&positions).Error
	if err != nil {
		return nil, err
	}
	offsetToStart := []kafka.TopicPartition{}
	for _, pos := range positions {
		var kafkaPosition transport.EventPosition
		err := json.Unmarshal(pos.Payload, &kafkaPosition)
		if err != nil {
			return nil, err
		}
		// Name is in format "topic@partition", extract the topic part
		topic := pos.Name
		if idx := strings.LastIndex(pos.Name, "@"); idx != -1 {
			topic = pos.Name[:idx]
		}
		offsetToStart = append(offsetToStart, kafka.TopicPartition{
			Topic:     &topic,
			Partition: kafkaPosition.Partition,
			Offset:    kafka.Offset(kafkaPosition.Offset),
		})
	}
	return offsetToStart, nil
}

// func getSaramaReceiverProtocol(transportConfig *transport.TransportConfig) (interface{}, error) {
// 	saramaConfig, err := config.GetSaramaConfig(transportConfig.KafkaConfig)
// 	if err != nil {
// 		return nil, err
// 	}
// 	// if set this to false, it will consume message from beginning when restart the client
// 	saramaConfig.Consumer.Offsets.AutoCommit.Enable = true
// 	saramaConfig.Consumer.Offsets.Initial = sarama.OffsetOldest
// 	// set the consumer groupId = clientId
// 	return kafka_sarama.NewConsumer([]string{transportConfig.KafkaConfig.BootstrapServer}, saramaConfig,
// 		transportConfig.KafkaConfig.ConsumerConfig.ConsumerID,
// 		transportConfig.KafkaConfig.ConsumerConfig.ConsumerTopic)
// }

func getConfluentReceiverProtocol(transportConfig *transport.TransportInternalConfig,
	topics []string, topicMetadataRefreshInterval int) (
	*kafka.Consumer, interface{}, error,
) {
	configMap, err := config.GetConfluentConfigMapByKafkaCredential(transportConfig.KafkaCredential,
		transportConfig.KafkaCredential.ConsumerGroupID, topicMetadataRefreshInterval)
	if err != nil {
		return nil, nil, err
	}
	log.Debugw("the configurations applied to the Kafka consumer", "configMap",
		utils.FilterSensitiveKafkaConfig(configMap))

	consumer, err := kafka.NewConsumer(configMap)
	if err != nil {
		return nil, nil, err
	}

	protocol, err := kafka_confluent.New(kafka_confluent.WithReceiver(consumer),
		kafka_confluent.WithReceiverTopics(topics))
	if err != nil {
		return nil, nil, err
	}
	return consumer, protocol, nil
}
