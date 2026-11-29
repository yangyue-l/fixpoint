package queue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// AMQP 用 RabbitMQ 实现任务队列。
//
// 关键配置及其理由：
//
//   - **quorum 队列**：经典队列的持久化靠定期刷盘，节点异常可能丢消息；
//     quorum 队列基于 Raft，写入多数派才 ack。代价是吞吐略低，任务队列的量级完全够用。
//   - **x-delivery-limit=3**：同一消息投递超过 3 次就转死信。
//     没有这个上限，一个必崩的任务会把消费者进程反复拖死（毒丸消息）。
//   - **prefetch = 并发数**：这是「并发闸门」的正确位置。
//     一期用进程内信号量，只能约束单进程；prefetch 约束的是本消费者手上压着几条未 ack，
//     扩到 N 个实例就是 N 倍并发，不需要改一行代码。
//   - **死信队列**：处理失败的消息进 DLQ 而不是无限重投，留着人工排查。
type AMQP struct {
	url      string
	queue    string
	dlq      string
	dlx      string
	prefetch int

	mu     sync.Mutex
	conn   *amqp.Connection // 仅用于发布
	pub    *amqp.Channel
	closed bool
}

// AMQPOptions 是 RabbitMQ 实现的构造参数。
type AMQPOptions struct {
	URL      string
	Queue    string // 主队列名，默认 codebug.tasks
	Prefetch int    // 每个消费者最多压着几条未 ack，默认 2
}

const (
	deadLetterSuffix = ".dlq"
	deadLetterKey    = "dead"
	maxDeliveryLimit = 3
)

// NewAMQP 建立连接并声明队列、交换机与死信队列。
func NewAMQP(opt AMQPOptions) (*AMQP, error) {
	if opt.URL == "" {
		return nil, errors.New("RabbitMQ 地址为空")
	}
	if opt.Queue == "" {
		opt.Queue = "codebug.tasks"
	}
	if opt.Prefetch <= 0 {
		opt.Prefetch = 2
	}
	q := &AMQP{
		url:      opt.URL,
		queue:    opt.Queue,
		dlq:      opt.Queue + deadLetterSuffix,
		dlx:      opt.Queue + ".dlx",
		prefetch: opt.Prefetch,
	}
	if err := q.connect(); err != nil {
		return nil, err
	}
	return q, nil
}

// Mode 实现 Queue。
func (q *AMQP) Mode() string { return "rabbitmq" }

// connect 建立发布通道并声明拓扑。
func (q *AMQP) connect() error {
	conn, err := amqp.DialConfig(q.url, amqp.Config{
		Heartbeat: 10 * time.Second,
		// 连接级超时：RabbitMQ 卡住时不要让 Dial 无限等
		Dial: amqp.DefaultDial(10 * time.Second),
	})
	if err != nil {
		return fmt.Errorf("连接 RabbitMQ 失败: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("创建通道失败: %w", err)
	}
	if err := declareTopology(ch, q.queue, q.dlq, q.dlx); err != nil {
		_ = conn.Close()
		return err
	}

	q.mu.Lock()
	q.conn, q.pub = conn, ch
	q.mu.Unlock()
	return nil
}

// declareTopology 声明死信交换机、死信队列与主队列。
//
// 所有实例都声明同一套拓扑，重复声明是幂等的——
// 但参数必须完全一致，否则 RabbitMQ 会报 PRECONDITION_FAILED。
func declareTopology(ch *amqp.Channel, name, dlq, dlx string) error {
	if err := ch.ExchangeDeclare(dlx, "direct", true, false, false, false, nil); err != nil {
		return fmt.Errorf("声明死信交换机失败: %w", err)
	}
	if _, err := ch.QueueDeclare(dlq, true, false, false, false, amqp.Table{
		"x-queue-type": "quorum",
	}); err != nil {
		return fmt.Errorf("声明死信队列失败: %w", err)
	}
	if err := ch.QueueBind(dlq, deadLetterKey, dlx, false, nil); err != nil {
		return fmt.Errorf("绑定死信队列失败: %w", err)
	}
	if _, err := ch.QueueDeclare(name, true, false, false, false, amqp.Table{
		"x-queue-type":              "quorum",
		"x-delivery-limit":          int32(maxDeliveryLimit),
		"x-dead-letter-exchange":    dlx,
		"x-dead-letter-routing-key": deadLetterKey,
	}); err != nil {
		return fmt.Errorf("声明任务队列失败: %w", err)
	}
	return nil
}

// Publish 实现 Queue。
func (q *AMQP) Publish(ctx context.Context, job Job) error {
	body, err := encode(job)
	if err != nil {
		return fmt.Errorf("序列化任务失败: %w", err)
	}

	q.mu.Lock()
	ch, closed := q.pub, q.closed
	q.mu.Unlock()
	if closed || ch == nil {
		return errors.New("队列已关闭")
	}

	err = ch.PublishWithContext(ctx, "", q.queue, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent, // 配合 quorum 队列才能落盘
		MessageId:    job.TaskID,
		Timestamp:    time.Now(),
		Type:         "task",
		Body:         body,
	})
	if err != nil {
		// 通道可能已经废了，丢掉让下次重建，避免后续全失败
		q.dropPublisher()
		return fmt.Errorf("投递任务失败: %w", err)
	}
	return nil
}

func (q *AMQP) dropPublisher() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pub != nil {
		_ = q.pub.Close()
	}
	if q.conn != nil {
		_ = q.conn.Close()
	}
	q.pub, q.conn = nil, nil
}

// Consume 实现 Queue：断线自动重连，指数退避到 30s 封顶。
//
// 消费者不重连的话，RabbitMQ 重启一次就得人工重启所有 worker——
// 那和「用 MQ 提升可用性」的初衷正好相反。
func (q *AMQP) Consume(ctx context.Context, h Handler) error {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		started := time.Now()
		err := q.consumeOnce(ctx, h)
		if ctx.Err() != nil {
			return nil
		}
		// 稳定跑过一段时间后再断线，说明连接本身是好的，退避回到起点。
		// 不重置的话，一次成功运行之后 backoff 会永远停在 30s——
		// RabbitMQ 重启时每个 worker 都要空等半分钟才开始接新任务。
		if time.Since(started) > 30*time.Second {
			backoff = time.Second
		}
		log.Printf("RabbitMQ 消费中断，%s 后重连: %v", backoff, err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// consumeOnce 跑一轮消费循环，连接断开时返回错误交给外层重连。
func (q *AMQP) consumeOnce(ctx context.Context, h Handler) error {
	conn, err := amqp.DialConfig(q.url, amqp.Config{
		Heartbeat: 10 * time.Second,
		Dial:      amqp.DefaultDial(10 * time.Second),
	})
	if err != nil {
		return fmt.Errorf("连接 RabbitMQ 失败: %w", err)
	}
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("创建消费通道失败: %w", err)
	}
	if err := declareTopology(ch, q.queue, q.dlq, q.dlx); err != nil {
		return err
	}
	// 并发闸门就在这里：最多压着 prefetch 条未 ack 的消息
	if err := ch.Qos(q.prefetch, 0, false); err != nil {
		return fmt.Errorf("设置 prefetch 失败: %w", err)
	}

	deliveries, err := ch.Consume(q.queue, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("开始消费失败: %w", err)
	}
	log.Printf("已开始消费队列 %s（prefetch=%d）", q.queue, q.prefetch)

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			_ = ch.Close()
			return nil
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("投递通道已关闭")
			}
			wg.Add(1)
			go func(d amqp.Delivery) {
				defer wg.Done()
				q.handle(ctx, d, h)
			}(d)
		}
	}
}

// handle 处理一条消息并按结果 ack / nack。
//
// 三种结局：
//   - 处理成功 → ack。
//   - 处理报错 → nack 不重投，进死信队列等人工排查（无限重投只会放大故障）。
//   - 进程正在退出 → nack 重投，让别的实例接手。
func (q *AMQP) handle(ctx context.Context, d amqp.Delivery, h Handler) {
	job, err := decode(d.Body)
	if err != nil {
		log.Printf("消息体解析失败，转入死信: %v", err)
		_ = d.Nack(false, false)
		return
	}

	log.Printf("收到任务 %s（repo=%s，重投=%v）", job.TaskID, job.Repo, d.Redelivered)
	err = h(ctx, job)

	switch {
	case ctx.Err() != nil:
		// 进程正在退出：任务可能没跑完，交还队列让别的实例接手。
		// 万一其实已经跑完了，重投也会被 runner 的终态检查挡掉，不会重复执行。
		_ = d.Nack(false, true)
	case err != nil:
		log.Printf("任务 %s 处理失败，转入死信: %v", job.TaskID, err)
		_ = d.Nack(false, false)
	default:
		_ = d.Ack(false)
	}
}

// Close 实现 Queue。
func (q *AMQP) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	q.closed = true
	if q.pub != nil {
		_ = q.pub.Close()
	}
	if q.conn != nil {
		return q.conn.Close()
	}
	return nil
}
