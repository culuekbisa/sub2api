package service

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// 本文件只使用构造函数、enqueueAsync/enqueueRecord、计数器与真实 worker 等既有接口，
// 用来钉住异步审核队列对外可见的契约：QueueSize 是丢弃阈值，零值服务入队是 no-op，
// 真实 worker 消费不丢不重。
//
// fork 的 ContentModerationService 在构造时就按 maxContentModerationQueueSize 分配固定
// 容量的任务队列，没有上游的懒分配/动态扩容实现（asyncQueueOf、asyncQueueLazy、
// growAsyncQueueLocked 等）。上游随 0.2.26 新增的
// TestContentModerationIdleServiceDoesNotReserveQueue / TestContentModerationIdleServiceMemoryIsBounded
// 断言的是“构造后不预留队列”，描述的是另一种队列设计而非 fork 的正确行为，
// 因此不随合并引入。
// fork 的 ContentModerationService 在构造时就按 maxContentModerationQueueSize 分配固定
// 容量的任务队列，没有上游的懒分配/动态扩容实现（asyncQueueOf、asyncQueueLazy、
// growAsyncQueueLocked 等）。上游随 0.2.26 新增的
// TestContentModerationIdleServiceDoesNotReserveQueue / TestContentModerationIdleServiceMemoryIsBounded
// 断言的是“构造后不预留队列”，与 fork 的实现直接矛盾，因此不随合并引入：
// 它们描述的是另一种队列设计，而不是 fork 的正确行为。

// TestContentModerationQueueSizeStillBoundsPendingTasks 钉住丢弃语义：待处理任务数达到
// QueueSize 即丢弃并计数；配置调大后可以继续接收；零值服务（未经构造函数）入队仍被忽略。
func TestContentModerationQueueSizeStillBoundsPendingTasks(t *testing.T) {
	cfg := defaultContentModerationConfig()
	cfg.QueueSize = 8
	svc := NewContentModerationService(nil, nil, nil, nil, nil, nil, nil, nil)
	for i := range 20 {
		svc.enqueueAsync(ContentModerationCheckInput{}, cfg, ContentModerationInput{}, fmt.Sprintf("bounded-%d", i), false)
	}
	if got := svc.asyncEnqueued.Load(); got != 8 {
		t.Fatalf("asyncEnqueued = %d for QueueSize=8, want 8", got)
	}
	if got := svc.asyncDropped.Load(); got != 12 {
		t.Fatalf("asyncDropped = %d for QueueSize=8, want 12", got)
	}
	if got := len(svc.asyncQueue); got != 8 {
		t.Fatalf("pending tasks = %d, want 8", got)
	}
	svc.enqueueRecord(ContentModerationCheckInput{}, cfg, &ContentModerationLog{RequestID: "record-over-limit"}, "", false, false)
	if got := svc.asyncDropped.Load(); got != 13 {
		t.Fatalf("asyncDropped = %d after a record enqueue on a full queue, want 13", got)
	}

	large := defaultContentModerationConfig()
	large.QueueSize = 4096
	grown := NewContentModerationService(nil, nil, nil, nil, nil, nil, nil, nil)
	for i := range 4096 {
		grown.enqueueAsync(ContentModerationCheckInput{}, large, ContentModerationInput{}, fmt.Sprintf("large-%d", i), false)
	}
	if got := grown.asyncEnqueued.Load(); got != 4096 {
		t.Fatalf("asyncEnqueued = %d for QueueSize=4096, want 4096", got)
	}
	if got := grown.asyncDropped.Load(); got != 0 {
		t.Fatalf("asyncDropped = %d below QueueSize=4096, want 0", got)
	}

	// 运行期调大 QueueSize 后，已到达旧上限的队列必须能继续接收。
	raised := defaultContentModerationConfig()
	raised.QueueSize = 8192
	for i := range 4096 {
		grown.enqueueAsync(ContentModerationCheckInput{}, raised, ContentModerationInput{}, fmt.Sprintf("raised-%d", i), false)
	}
	grown.enqueueAsync(ContentModerationCheckInput{}, raised, ContentModerationInput{}, "raised-over-limit", false)
	if got := grown.asyncEnqueued.Load(); got != 8192 {
		t.Fatalf("asyncEnqueued = %d after raising QueueSize to 8192, want 8192", got)
	}
	if got := grown.asyncDropped.Load(); got != 1 {
		t.Fatalf("asyncDropped = %d after exceeding QueueSize=8192, want 1", got)
	}
	if got := len(grown.asyncQueue); got != 8192 {
		t.Fatalf("pending tasks = %d, want 8192", got)
	}

	zero := &ContentModerationService{}
	zero.enqueueAsync(ContentModerationCheckInput{}, cfg, ContentModerationInput{}, "zero", false)
	zero.enqueueRecord(ContentModerationCheckInput{}, cfg, &ContentModerationLog{RequestID: "zero"}, "", false, false)
	if zero.asyncEnqueued.Load() != 0 || zero.asyncDropped.Load() != 0 || zero.asyncQueue != nil {
		t.Fatalf("zero-value service must ignore enqueues: enqueued=%d dropped=%d queue=%v",
			zero.asyncEnqueued.Load(), zero.asyncDropped.Load(), zero.asyncQueue != nil)
	}
}

// TestContentModerationWorkerConsumesConcurrentQueue 走构造函数启动的真实 worker：
// 4 个生产者并发写入 400 条记录任务，每条必须恰好落库一次，队列最终清空。
func TestContentModerationWorkerConsumesConcurrentQueue(t *testing.T) {
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.Mode = ContentModerationModePreBlock
	cfg.WorkerCount = 4
	cfg.QueueSize = 4096
	svc, repo := newContentModerationModelFilterTestService(t, cfg)

	const producers = 4
	const perProducer = 100
	const total = producers * perProducer
	var group sync.WaitGroup
	for p := range producers {
		group.Add(1)
		go func(producer int) {
			defer group.Done()
			for i := range perProducer {
				svc.enqueueRecord(
					ContentModerationCheckInput{},
					cfg,
					&ContentModerationLog{
						RequestID: fmt.Sprintf("worker-%d-%d", producer, i),
						Mode:      ContentModerationModePreBlock,
						Action:    ContentModerationActionAllow,
					},
					"",
					false,
					false,
				)
			}
		}(p)
	}
	group.Wait()

	deadline := time.Now().Add(10 * time.Second)
	for svc.asyncProcessed.Load() < total && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if got := svc.asyncEnqueued.Load(); got != total {
		t.Fatalf("asyncEnqueued = %d, want %d", got, total)
	}
	if got := svc.asyncProcessed.Load(); got != total {
		t.Fatalf("asyncProcessed = %d, want %d", got, total)
	}
	logs := repo.snapshotLogs()
	if len(logs) != total {
		t.Fatalf("persisted logs = %d, want %d", len(logs), total)
	}
	seen := make(map[string]struct{}, len(logs))
	for _, log := range logs {
		if _, exists := seen[log.RequestID]; exists {
			t.Fatalf("duplicate persisted request id %q", log.RequestID)
		}
		seen[log.RequestID] = struct{}{}
	}
}
