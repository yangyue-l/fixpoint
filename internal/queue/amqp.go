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
//
// 发布通道是可重建的：conn/pub 只在投递用，断了由 watchClose 清空、
// 下一投重建。消费端每次 consumeOnce 自己建连，两者互不牵连。
type AMQP struct {
	url      string
	queue    string
	dlq      string
	dlx      string
	prefetch int

	mu     sync.Mutex
	conn   *amqp.Connection // 仅用于发布，断线后置空待重建
	pub    *amqp.Channel
	closed bool
}

// AMQPOptions 是 RabbitMQ 实现的构造参数。
type AMQPOptions struct {
	URL      string
	Queue    string // 主队列名，默认 fixpoint.tasks
	Prefetch int    // 每个消费者最多压着几条未 ack，默认 2
}

const (
	deadLetterSuffix = ".dlq"
	deadLetterKey    = "dead"
	maxDeliveryLimit = 3

	// publishConfirmTimeout 是等 broker 明确确认的上限。
	//
	// 单独给一个超时，而不是直接用请求的 ctx：请求 ctx 未必有 deadline，
	// broker 半死时会把这条连接一直挂着，直到客户端自己断开。
	publishConfirmTimeout = 5 * time.Second
)

// NewAMQP 建立连接并声明队列、交换机与死信队列。
func NewAMQP(opt AMQPOptions) (*AMQP, error) {
	if opt.URL == "" {
		return nil, errors.New("RabbitMQ 地址为空")
	}
	if opt.Queue == "" {
		opt.Queue = "fixpoint.tasks"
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

// connect 建立发布通道并声明拓扑（初始化用，加锁后转 connectLocked）。
func (q *AMQP) connect() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.connectLocked()
}

// connectLocked 在已持锁的前提下建连并启动关闭监听。
//
// 锁内 Dial 是刻意的：只有首连和断线重建会走到这里，而这两条路径上本来就没有
// 可用连接。串行化换来的是「一次故障只重建一条连接」，而不是每个 goroutine
// 各建一条、互相把对方刚建好的关掉。
//
// 失败时把半成品连接关掉——否则每次重建失败都泄漏一条 TCP 连接。
func (q *AMQP) connectLocked() error {
	if q.closed {
		return errors.New("队列已关闭")
	}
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
	// 开启发布确认：任务表已经写了 pending，投递这一步不能靠「写进 TCP 缓冲区」
	// 当成功——broker 半死、磁盘满、队列被删全都会让 Publish 返回 nil，
	// 用户看到的是永远不动的进度条，日志里却一片正常。
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("开启发布确认失败: %w", err)
	}
	if err := declareTopology(ch, q.queue, q.dlq, q.dlx); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return err
	}

	q.conn, q.pub = conn, ch
	go q.watchClose(conn)
	return nil
}

// watchClose 盯着发布连接，断了就把发布端清空，让下一次 Publish 重建。
//
// 没有它，被 broker 踢掉的连接会一直留在 q.pub 里：Publish 写进内核缓冲区
// 照样返回 nil，消息却谁也没收到——比直接报错更难查。
//
// 主动关闭（Close / dropPublisher）时调用方已经先把 q.conn 置空，
// 这里的指针比较自然不成立，不会误清新连接。
func (q *AMQP) watchClose(conn *amqp.Connection) {
	errs := conn.NotifyClose(make(chan *amqp.Error, 1))
	cause, ok := <-errs

	q.mu.Lock()
	stale := q.conn == conn
	if stale {
		q.pub, q.conn = nil, nil
	}
	q.mu.Unlock()

	// ok=false 表示是本进程关的，没什么可告警
	if ok && stale {
		log.Printf("RabbitMQ 发布连接断开（%v），下次投递时重建", cause)
	}
}

// publisher 返回可用的发布通道，没有就重建。
//
// 投递路径不能假设「初始化时连上就永远连上」：RabbitMQ 重启、网络抖动、
// broker 主动踢连接都会让旧通道失效，重建的责任必须落在使用者身上。
func (q *AMQP) publisher() (*amqp.Channel, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil, errors.New("队列已关闭")
	}
	if q.pub != nil {
		return q.pub, nil
	}
	if err := q.connectLocked(); err != nil {
		return nil, err
	}
	return q.pub, nil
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
//
// 失败会被重试一次：第一次用现有通道，出错就丢掉重建再试。
// 只试一次的话，RabbitMQ 重启后的第一条投递必然失败；无限重试又会在
// broker 真挂掉时把调用方一直拖着——两次是「扛住抖动」和「快速失败」的折中。
func (q *AMQP) Publish(ctx context.Context, job Job) error {
	body, err := encode(job)
	if err != nil {
		return fmt.Errorf("序列化任务失败: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		// 客户端已经断开就别再白建一条连接
		if err := ctx.Err(); err != nil {
			lastErr = err
			break
		}
		ch, err := q.publisher()
		if err != nil {
			// 连都连不上，立刻重启一轮没有意义，把原因直接抛给调用方
			lastErr = err
			break
		}
		err = q.publishConfirmed(ctx, ch, body, job)
		if err == nil {
			return nil
		}
		lastErr = err
		// 通道可能已经废了，丢掉让下一次重建，避免后续全失败
		q.dropPublisher(ch)
		if errors.Is(err, context.DeadlineExceeded) {
			// 等到超时说明消息可能已经在 broker 手上了：重发只会多一条重复投递，
			// 这条重复由 runner 的终态检查吃掉；再等一轮只是把调用方拖久五秒。
			break
		}
	}
	return fmt.Errorf("投递任务失败: %w", lastErr)
}

// publishConfirmed 投递一条消息，并等 broker 明确收下。
//
// 原生 Publish 返回 nil 只代表「写出去了」：broker 半死、磁盘满、队列被删
// 在调用方看来和成功一模一样。任务表此时已经是 pending，于是任务就永远停在
// pending——这正是用 MQ 想解决的「任务凭空消失」，只是换了个位置发生。
func (q *AMQP) publishConfirmed(ctx context.Context, ch *amqp.Channel, body []byte, job Job) error {
	dc, err := ch.PublishWithDeferredConfirmWithContext(ctx, "", q.queue, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent, // 配合 quorum 队列才能落盘
		MessageId:    job.TaskID,
		Timestamp:    time.Now(),
		Type:         "task",
		Body:         body,
	})
	if err != nil {
		return err
	}
	if dc == nil {
		// 没开确认模式的通道不会给确认对象，这里按失败处理，而不是假装成功
		return errors.New("通道未开启发布确认")
	}

	confirmCtx, cancel := context.WithTimeout(ctx, publishConfirmTimeout)
	defer cancel()
	acked, err := dc.WaitContext(confirmCtx)
	if err != nil {
		return fmt.Errorf("等待 broker 确认超时: %w", err)
	}
	if !acked {
		// broker 明确 nack，或通道在等待期间被关掉，都会走到这里
		return errors.New("broker 未确认该消息")
	}
	return nil
}

// dropPublisher 丢掉一条失效的发布通道。
//
// 只关自己拿到的那一个：并发投递时别的 goroutine 可能已经重建好了新连接，
// 无条件关会把刚修好的通道一起打死，然后大家轮流互相踩。
func (q *AMQP) dropPublisher(ch *amqp.Channel) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pub != ch {
		return
	}
	pub, conn := q.pub, q.conn
	// 先置空再关：conn.Close() 会触发 watchClose，它靠这个顺序区分
	// 「主动关闭」和「被断开」，不会再去清一次
	q.pub, q.conn = nil, nil
	if pub != nil {
		_ = pub.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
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
//
// 同样先置空再关：watchClose 靠 q.conn 的指针判断自己是不是「当前这一代」，
// 不先清掉的话它会把这次正常关闭当成异常断开，多打一条误导人的日志。
func (q *AMQP) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	q.closed = true
	pub, conn := q.pub, q.conn
	q.pub, q.conn = nil, nil
	if pub != nil {
		_ = pub.Close()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}
