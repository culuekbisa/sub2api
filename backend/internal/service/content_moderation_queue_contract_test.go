package service

import (
	"context"
	"encoding/json"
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

// TestContentModerationStopEndsBackgroundGoroutines：Stop 要等构造函数启动的 worker 与清理协程全部退出才返回——
// 正在处理任务的 worker 处理完再退出，正在空等任务的、以及编号超出配置 WorkerCount 正在退避的 worker 都要被唤醒；
// 重复调用、没有启动协程的服务与零值服务上调用都安全。没有 Stop 时这些协程永不退出，测试里会一直读 time.Now，
// 与改 time.Local 的测试形成数据竞争。
func TestContentModerationStopEndsBackgroundGoroutines(t *testing.T) {
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.Mode = ContentModerationModePreBlock
	cfg.WorkerCount = 2
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	repo := &contentModerationBlockingLogRepo{
		contentModerationTestRepo: &contentModerationTestRepo{},
		entered:                   make(chan struct{}),
		release:                   make(chan struct{}),
	}
	releaseTask := sync.OnceFunc(func() { close(repo.release) })
	t.Cleanup(releaseTask) // 失败提前退出时也放行，不留下卡在 CreateLog 里的 worker
	// 不经 newContentModerationModelFilterTestService：它注册的 t.Cleanup(svc.Stop) 在协程不退出时会把测试挂到超时，
	// 这里要在超时内直接报失败。
	svc := NewContentModerationService(
		&contentModerationTestSettingRepo{values: map[string]string{
			SettingKeyRiskControlEnabled:      "true",
			SettingKeyContentModerationConfig: string(rawCfg),
		}},
		repo,
		&contentModerationTestHashCache{},
		nil, nil, nil, nil, nil,
	)
	svc.enqueueRecord(ContentModerationCheckInput{}, cfg, &ContentModerationLog{
		RequestID: "stop-in-flight",
		Mode:      ContentModerationModePreBlock,
		Action:    ContentModerationActionAllow,
	}, "", false, false)
	select {
	case <-repo.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no worker picked up the queued task")
	}

	done := stopInBackground(svc, 2)
	select {
	case <-done:
		t.Fatal("Stop returned while a worker was still processing a task")
	case <-time.After(200 * time.Millisecond):
	}
	releaseTask()
	requireStopReturns(t, done, "service with workers")
	if got := svc.asyncProcessed.Load(); got != 1 {
		t.Fatalf("asyncProcessed = %d, want the in-flight task finished before Stop returned", got)
	}
	if got := len(repo.snapshotLogs()); got != 1 {
		t.Fatalf("persisted logs = %d, want 1", got)
	}

	requireStopReturns(t, stopInBackground(NewContentModerationService(nil, nil, nil, nil, nil, nil, nil, nil), 1), "service without workers")
	requireStopReturns(t, stopInBackground(&ContentModerationService{}, 1), "zero-value service")
}

// TestContentModerationStopWaitsForRuntimeSnapshotRefresh：快照过期后在后台刷新的协程也要等它结束，Stop 才返回。
func TestContentModerationStopWaitsForRuntimeSnapshotRefresh(t *testing.T) {
	settings := &contentModerationRuntimeSettingRepo{values: map[string]string{
		SettingKeyRiskControlEnabled:      "true",
		SettingKeyContentModerationConfig: runtimeCacheTestConfig(t, "blocked"),
	}}
	svc := runtimeCacheTestService(settings, time.Nanosecond)
	input := runtimeCacheTestInput("blocked")
	if _, err := svc.Check(context.Background(), input); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseRefresh := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseRefresh) // 失败提前退出时也放行，不留下卡住的刷新
	settings.blockNextMultiple(started, release)
	// Windows 单调时钟步进约 0.5ms，反复调用直到快照过期、触发后台刷新。
	deadline := time.Now().Add(5 * time.Second)
	for refreshing := false; !refreshing; {
		if time.Now().After(deadline) {
			t.Fatal("the snapshot refresh did not start")
		}
		_, _ = svc.Check(context.Background(), input)
		select {
		case <-started:
			refreshing = true
		case <-time.After(time.Millisecond):
		}
	}

	done := stopInBackground(svc, 1)
	select {
	case <-done:
		t.Fatal("Stop returned while a runtime snapshot refresh was still running")
	case <-time.After(200 * time.Millisecond):
	}
	releaseRefresh()
	requireStopReturns(t, done, "service with an in-flight refresh")
}

// stopInBackground 在后台调用 times 次 Stop，全部返回后关闭返回的通道。
func stopInBackground(svc *ContentModerationService, times int) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		for range times {
			svc.Stop()
		}
		close(done)
	}()
	return done
}

func requireStopReturns(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Stop did not return within 5s on a %s", what)
	}
}

// contentModerationBlockingLogRepo 让第一次 CreateLog 停住，直到测试放行。
type contentModerationBlockingLogRepo struct {
	*contentModerationTestRepo
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *contentModerationBlockingLogRepo) CreateLog(ctx context.Context, log *ContentModerationLog) error {
	r.once.Do(func() { close(r.entered) })
	<-r.release
	return r.contentModerationTestRepo.CreateLog(ctx, log)
}
