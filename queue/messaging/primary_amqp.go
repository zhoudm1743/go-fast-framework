package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"github.com/zhoudm1743/go-fast-framework/contracts"
)

type deliveryFunc func(ctx context.Context, topic string, body []byte, ack func() error, nack func(requeue bool) error)

// primaryTransport 主通道抽象（生产为 amqpPrimary，测试可注入可控替身）。
type primaryTransport interface {
	Publish(ctx context.Context, msg contracts.RawMessage) error
	EnsureTopic(topic string)
	Up() bool
	Run(ctx context.Context, deliver deliveryFunc) error
	Close() error
}

// amqpPrimary RabbitMQ 主通道：自动重连、幂等重声明拓扑、Publisher Confirm 发布。
type amqpPrimary struct {
	cfg     Config
	log     contracts.Log
	mu      sync.Mutex
	topics  map[string]int
	pubConn *amqp091.Connection
	pubCh   *amqp091.Channel
	up      atomic.Bool
	changed chan struct{}
	closed  atomic.Bool
}

func newAMQPPrimary(cfg Config, log contracts.Log) *amqpPrimary {
	return &amqpPrimary{
		cfg:     cfg,
		log:     log,
		topics:  make(map[string]int),
		changed: make(chan struct{}, 1),
	}
}

func (p *amqpPrimary) Up() bool { return p.up.Load() }

func (p *amqpPrimary) EnsureTopic(topic string) {
	p.mu.Lock()
	if _, ok := p.topics[topic]; !ok {
		p.topics[topic] = 1
	}
	p.mu.Unlock()
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *amqpPrimary) Publish(ctx context.Context, msg contracts.RawMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	p.mu.Lock()
	if !p.up.Load() || p.pubCh == nil {
		p.mu.Unlock()
		return errors.New("[GoFast] messaging: primary rabbitmq unavailable")
	}
	ch := p.pubCh
	dconf, err := ch.PublishWithDeferredConfirmWithContext(ctx, p.cfg.Exchange, msg.Topic, true, false, amqp091.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp091.Persistent,
		Body:         data,
		Timestamp:    time.Now(),
		Headers: amqp091.Table{
			"msg_id":     msg.ID,
			"request_id": msg.RequestID,
			"key":        msg.Key,
			"type":       msg.Type,
			"attempt":    int64(msg.Attempt),
		},
	})
	p.mu.Unlock()

	if err != nil {
		p.up.Store(false)
		return err
	}
	timer := time.NewTimer(p.cfg.PublishTimeout)
	defer timer.Stop()
	select {
	case <-dconf.Done():
		if !dconf.Acked() {
			p.up.Store(false)
			return errors.New("[GoFast] messaging: primary rabbitmq nacked publish")
		}
		return nil
	case <-timer.C:
		p.up.Store(false)
		return errors.New("[GoFast] messaging: primary rabbitmq publish confirm timeout")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *amqpPrimary) Run(ctx context.Context, deliver deliveryFunc) error {
	defer p.setUp(false)
	for {
		if ctx.Err() != nil || p.closed.Load() {
			return nil
		}
		err := p.connectAndServe(ctx, deliver)
		p.setUp(false)
		if ctx.Err() != nil || p.closed.Load() {
			return nil
		}
		if err != nil {
			p.log.WithError(err).Warn("[GoFast] messaging: rabbitmq 连接断开，准备重连")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-p.changed:
			// 拓扑变更立即重建
		case <-time.After(p.cfg.ReconnectDelay):
		}
	}
}

func (p *amqpPrimary) setUp(up bool) {
	p.up.Store(up)
	p.mu.Lock()
	p.pubCh = nil
	p.pubConn = nil
	p.mu.Unlock()
}

func (p *amqpPrimary) connectAndServe(ctx context.Context, deliver deliveryFunc) error {
	dial := func() (*amqp091.Connection, error) {
		return amqp091.DialConfig(p.cfg.RabbitMQURL, amqp091.Config{
			Heartbeat: 10 * time.Second,
			Dial: func(network, addr string) (net.Conn, error) {
				d := net.Dialer{Timeout: 5 * time.Second}
				return d.Dial(network, addr)
			},
		})
	}

	p.mu.Lock()
	topics := make(map[string]int, len(p.topics))
	for t, c := range p.topics {
		topics[t] = c
	}
	p.mu.Unlock()

	subConn, err := dial()
	if err != nil {
		return err
	}
	defer func() { _ = subConn.CloseDeadline(time.Now().Add(time.Second)) }()

	subCh, err := subConn.Channel()
	if err != nil {
		return err
	}
	if err := p.declareTopology(subCh, topics); err != nil {
		_ = subCh.Close()
		return err
	}

	pubConn, err := dial()
	if err != nil {
		return err
	}
	defer func() { _ = pubConn.CloseDeadline(time.Now().Add(time.Second)) }()
	pubCh, err := pubConn.Channel()
	if err != nil {
		return err
	}
	if err := p.declareTopology(pubCh, topics); err != nil {
		_ = pubCh.Close()
		return err
	}
	if err := pubCh.Confirm(false); err != nil {
		_ = pubCh.Close()
		return err
	}

	p.mu.Lock()
	p.pubConn = pubConn
	p.pubCh = pubCh
	p.up.Store(true)
	p.mu.Unlock()

	for topic, conc := range topics {
		if conc <= 0 {
			conc = 1
		}
		cch, err := subConn.Channel()
		if err != nil {
			return err
		}
		_ = cch.Qos(conc*2, 0, false)
		qname := p.cfg.QueuePrefix + "." + topic
		deliveries, err := cch.ConsumeWithContext(ctx, qname, "", false, false, false, false, nil)
		if err != nil {
			_ = cch.Close()
			return err
		}
		for i := 0; i < conc; i++ {
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case d, ok := <-deliveries:
						if !ok {
							return
						}
						deliver(ctx, topic, d.Body,
							func() error { return d.Ack(false) },
							func(requeue bool) error { return d.Nack(false, requeue) })
					}
				}
			}()
		}
	}

	notifyClose := subConn.NotifyClose(make(chan *amqp091.Error, 1))
	select {
	case <-ctx.Done():
		return nil
	case <-p.changed:
		return nil
	case amqpErr := <-notifyClose:
		if amqpErr != nil {
			return amqpErr
		}
		return errors.New("rabbitmq connection closed")
	}
}

func (p *amqpPrimary) declareTopology(ch *amqp091.Channel, topics map[string]int) error {
	if err := ch.ExchangeDeclare(p.cfg.Exchange, "topic", true, false, false, false, nil); err != nil {
		return err
	}
	for topic := range topics {
		qname := p.cfg.QueuePrefix + "." + topic
		if _, err := ch.QueueDeclare(qname, true, false, false, false, nil); err != nil {
			return err
		}
		if err := ch.QueueBind(qname, topic, p.cfg.Exchange, false, nil); err != nil {
			return err
		}
		dlq := qname + ".dlq"
		if _, err := ch.QueueDeclare(dlq, true, false, false, false, nil); err != nil {
			return err
		}
		if err := ch.QueueBind(dlq, topic+".dlq", p.cfg.Exchange, false, nil); err != nil {
			return err
		}
	}
	return nil
}

func (p *amqpPrimary) Close() error {
	p.closed.Store(true)
	p.setUp(false)
	return nil
}
