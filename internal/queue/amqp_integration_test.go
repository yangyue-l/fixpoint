package queue

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// 打真实 RabbitMQ 的集成测试。未设置 RABBITMQ_URL 时自动跳过。
//
//   docker compose up -d rabbitmq
//   $env:RABBITMQ_URL="amqp://codebug:codebug123@127.0.0.1:5672/"
//   go test ./internal/queue/ -run Integration -v

func amqpURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		t.Skip("未设置 RABBITMQ_URL，跳过 RabbitMQ 集成测试")
	}
	return url
}

// newTestQueue 每个用例用独立队列名，互不干扰，结束后连同死信一起删掉。
func newTestQueue(t *testing.T) (*AMQP, string) {
	t.Helper()
	url := amqpURL(t)
	name := "itest." + time.Now().Format("150405.000000")
	q, err := NewAMQP(AMQPOptions{URL: url, Queue: name, Prefetch: 1})
	if err != nil {
		t.Fatalf("初始化队列失败: %v", err)
	}
	t.Cleanup(func() {
		_ = q.Close()
		cleanupQueue(t, url, name)
	})
	return q, name
}

func cleanupQueue(t *testing.T, url, name string) {
	t.Helper()
	conn, err := amqp.Dial(url)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		return
	}
	_, _ = ch.QueueDelete(name, false, false, false)
	_, _ = ch.QueueDelete(name+deadLetterSuffix, false, false, false)
	_ = ch.ExchangeDelete(name+".dlx", false, false)
}

// TestIntegrationPublishConsume 覆盖投递 → 消费 → ack 的主路径。
func TestIntegrationPublishConsume(t *testing.T) {
	q, _ := newTestQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	got := make(chan Job, 1)
	go func() {
		_ = q.Consume(ctx, func(_ context.Context, job Job) error {
			got <- job
			return nil
		})
	}()

	want := Job{
		TaskID:        "itest-consume-" + time.Now().Format("150405.000000"),
		Repo:          "D:/tmp-codebug-fixture",
		Problem:       "折扣边界错误",
		MaxIterations: 40,
		AllowTestEdit: true,
	}
	if err := q.Publish(ctx, want); err != nil {
		t.Fatalf("投递失败: %v", err)
	}

	select {
	case job := <-got:
		if job.TaskID != want.TaskID || job.Repo != want.Repo ||
			job.Problem != want.Problem || job.MaxIterations != want.MaxIterations || !job.AllowTestEdit {
			t.Fatalf("消息内容不符\n got=%+v\nwant=%+v", job, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("15s 内没消费到消息")
	}

	time.Sleep(300 * time.Millisecond) // 等 ack 落地，避免退出时把消息退回队列
}

// TestIntegrationRedeliveryOnDisconnect 是这一期最关键的一条断言：
// 消费者拿到消息后进程死掉（未 ack 就断连），消息必须被重投给别的消费者。
//
// 没有这条性质，「重启丢任务」的问题就没解决，换 MQ 也就失去意义。
func TestIntegrationRedeliveryOnDisconnect(t *testing.T) {
	url := amqpURL(t)
	q, name := newTestQueue(t)
	ctx := context.Background()

	want := Job{TaskID: "itest-redeliver-" + time.Now().Format("150405.000000"), Repo: "D:/x", Problem: "y"}
	if err := q.Publish(ctx, want); err != nil {
		t.Fatalf("投递失败: %v", err)
	}

	// 消费者 1：拿到消息后不 ack，直接断连（等价于进程被 kill）
	conn1, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	ch1, err := conn1.Channel()
	if err != nil {
		t.Fatalf("建通道失败: %v", err)
	}
	if err := declareTopology(ch1, name, name+deadLetterSuffix, name+".dlx"); err != nil {
		t.Fatalf("声明拓扑失败: %v", err)
	}
	if err := ch1.Qos(1, 0, false); err != nil {
		t.Fatalf("设置 prefetch 失败: %v", err)
	}
	d1, err := ch1.Consume(name, "", false, false, false, false, nil)
	if err != nil {
		t.Fatalf("开始消费失败: %v", err)
	}

	select {
	case <-d1:
		// 拿到就断，故意不 ack
	case <-time.After(15 * time.Second):
		t.Fatal("消费者 1 没拿到消息")
	}
	_ = conn1.Close()

	// 消费者 2：应该收到同一条消息，且被标记为重投
	conn2, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("重连失败: %v", err)
	}
	defer func() { _ = conn2.Close() }()
	ch2, err := conn2.Channel()
	if err != nil {
		t.Fatalf("建通道失败: %v", err)
	}
	d2, err := ch2.Consume(name, "", false, false, false, false, nil)
	if err != nil {
		t.Fatalf("开始消费失败: %v", err)
	}

	select {
	case msg := <-d2:
		if !msg.Redelivered {
			t.Fatal("消息没被标记为重投，说明它被当成已消费丢掉了")
		}
		job, err := decode(msg.Body)
		if err != nil {
			t.Fatalf("解析消息失败: %v", err)
		}
		if job.TaskID != want.TaskID {
			t.Fatalf("重投的不是同一条消息: %s vs %s", job.TaskID, want.TaskID)
		}
		if err := msg.Ack(false); err != nil {
			t.Fatalf("ack 失败: %v", err)
		}
		t.Logf("断连后消息成功重投: %s", job.TaskID)
	case <-time.After(20 * time.Second):
		t.Fatal("消费者断连后消息没有重投——重启丢任务的问题没解决")
	}
}

// TestIntegrationDeadLetter 覆盖毒丸消息：处理失败的消息必须进死信队列，
// 而不是无限重投把消费者拖死。
func TestIntegrationDeadLetter(t *testing.T) {
	url := amqpURL(t)
	q, name := newTestQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	if err := q.Publish(ctx, Job{TaskID: "itest-poison-" + time.Now().Format("150405.000000")}); err != nil {
		t.Fatalf("投递失败: %v", err)
	}

	go func() {
		_ = q.Consume(ctx, func(context.Context, Job) error {
			return errors.New("模拟基础设施失败")
		})
	}()

	// 直接去死信队列里找
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("建通道失败: %v", err)
	}
	dl, err := ch.Consume(name+deadLetterSuffix, "", true, false, false, false, nil)
	if err != nil {
		t.Fatalf("消费死信队列失败: %v", err)
	}

	select {
	case msg := <-dl:
		job, err := decode(msg.Body)
		if err != nil {
			t.Fatalf("解析死信失败: %v", err)
		}
		if job.Repo != "" || job.TaskID == "" {
			t.Fatalf("死信内容异常: %+v", job)
		}
		t.Logf("消息已进死信队列: %s", job.TaskID)
	case <-time.After(20 * time.Second):
		t.Fatal("处理失败的消息没有进死信队列，会无限重投")
	}
}

// TestIntegrationMode 确认 Mode 暴露的是 rabbitmq。
func TestIntegrationMode(t *testing.T) {
	q, _ := newTestQueue(t)
	if got := q.Mode(); got != "rabbitmq" {
		t.Fatalf("Mode() = %q", got)
	}
}
