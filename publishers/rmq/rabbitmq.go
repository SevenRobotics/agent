package rmq

import (
	"context"
	"errors"
	amqp "github.com/rabbitmq/amqp091-go"
	"go_agent/config"
	"net"
	"net/url"
	"time"
)

const operationTimeout = 5 * time.Second

type writeTimeoutConn struct{ net.Conn }

func (c writeTimeoutConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(operationTimeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

type RabbitClient interface {
	Close() error
	IsReady() bool
	NewExchangeDeclare(exchangeName, kind string, durable, autodelete bool) error
	NewQueueDeclare(queueName string, durable, autodelete bool) error
	CreateBinding(name string, binding string, exchange string) error
	Send(ctx context.Context, exchange, routingKey string, options amqp.Publishing) error
	Receive(ctx context.Context, queue, consumer string, autoAck bool) (<-chan amqp.Delivery, error)
}

// Session owns one transport. Closing the socket interrupts blocked AMQP RPCs.
type Session struct {
	ch         *amqp.Channel
	socket     net.Conn
	stopCancel func() bool
	Closed     <-chan *amqp.Error
}

func Open(ctx context.Context, cfg config.RMQConfig) (*Session, error) {
	if cfg.Host == "" || cfg.Username == "" || cfg.Password == "" || cfg.Vhost == "" {
		return nil, errors.New("incomplete RabbitMQ configuration")
	}
	uri := url.URL{Scheme: "amqp", Host: cfg.Host, User: url.UserPassword(cfg.Username, cfg.Password), Path: "/" + cfg.Vhost}
	s := &Session{}
	conn, err := amqp.DialConfig(uri.String(), amqp.Config{Heartbeat: 5 * time.Second, Dial: func(network, address string) (net.Conn, error) {
		d := net.Dialer{Timeout: operationTimeout}
		socket, err := d.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		s.socket = socket
		s.stopCancel = context.AfterFunc(ctx, func() { socket.Close() })
		if err := socket.SetDeadline(time.Now().Add(operationTimeout)); err != nil {
			return nil, err
		}
		return writeTimeoutConn{socket}, nil
	}})
	if err != nil {
		s.Close()
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			return nil, errors.New("invalid RabbitMQ address")
		}
		return nil, err
	}
	err = s.bounded(func() error {
		var openErr error
		s.ch, openErr = conn.Channel()
		return openErr
	})
	if err != nil {
		s.Close()
		return nil, err
	}
	s.Closed = s.ch.NotifyClose(make(chan *amqp.Error, 1))
	return s, nil
}
func (s *Session) Close() error {
	if s.stopCancel != nil {
		s.stopCancel()
	}
	if s.socket != nil {
		return s.socket.Close()
	}
	return nil
}
func (s *Session) IsReady() bool { return !s.ch.IsClosed() }
func (s *Session) bounded(op func() error) error {
	timer := time.AfterFunc(operationTimeout, func() { s.socket.Close() })
	defer timer.Stop()
	return op()
}
func (s *Session) Probe() error { return s.bounded(func() error { return s.ch.Qos(1, 0, false) }) }
func (s *Session) NewExchangeDeclare(name, kind string, durable, auto bool) error {
	return s.bounded(func() error { return s.ch.ExchangeDeclare(name, kind, durable, auto, false, false, nil) })
}
func (s *Session) NewQueueDeclare(name string, durable, auto bool) error {
	return s.bounded(func() error { _, err := s.ch.QueueDeclare(name, durable, auto, false, false, nil); return err })
}
func (s *Session) CreateBinding(name, key, exchange string) error {
	return s.bounded(func() error { return s.ch.QueueBind(name, key, exchange, false, nil) })
}
func (s *Session) Send(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.bounded(func() error { return s.ch.PublishWithContext(ctx, exchange, key, true, false, msg) })
}
func (s *Session) Receive(ctx context.Context, queue, consumer string, auto bool) (deliveries <-chan amqp.Delivery, err error) {
	if err = s.Probe(); err != nil {
		return nil, err
	}
	err = s.bounded(func() error {
		var e error
		deliveries, e = s.ch.ConsumeWithContext(ctx, queue, consumer, auto, false, false, false, nil)
		return e
	})
	return
}
