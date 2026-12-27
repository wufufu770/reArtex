package server

import (
	"fmt"
	"log"
	"strconv"
	"time"
)

// 四类健康探针（D-09-W2，0.15.140）：worker_pool / llm / db / egress。
// scheduler 每 60s 节流跑一轮，结果写 health_status 表（db 层访问器）。
//
// 纪律（卡面）：
//   - 探针自身无出网/无提权：全部信号来自进程内状态与本地 DB 只读查询；
//   - egress 探针是【只读回归】：读范围判定入口对未归属任务（task 0）的返回，
//     断言允许集为空（「未归属拒绝」基线成立）——绝不临时改策略做「拔线」
//     验证，也绝不发真实流量；
//   - 探针失败不杀任务：只写表 + 记日志，不触碰任务生命周期/路由/派发；
//   - 四探针各自独立失败（一个挂不影响其他；单探针 panic 也被 recover 隔离）。
//
// Supervisor 推送缺口（如实登记，与 D-05 租约事件同款先例）：eventTarget 词表
// 无 health 类，发出必然被「未知事件」拒收成哑事件——本批不推（结果面由
// health_status 表承载，D-01-W3 统一扩展事件词表后接线），不是静默：失败探针
// 逐条记日志。

const (
	// schedKeyHealthProbe 是健康探针的调度水位键（60s 节流，形态同
	// schedKeyLeaseSweep）。db 探针的写延时也用它度量（本轮节流键写入本身
	// 是一次真实轻量写）。
	schedKeyHealthProbe = "health_probe_last"
	// healthProbeInterval 是探针周期（卡面：60s；tick 5s 靠水位节流）。
	healthProbeInterval = 60 * time.Second
	// healthDBWriteKey 是 db 探针的轻量写落点（调度状态 KV 的一行 UPSERT）。
	healthDBWriteKey = "health_probe_db_write"
)

// healthProbeResult 是一个探针的结论。
type healthProbeResult struct {
	Probe     string
	OK        bool
	Detail    string
	LatencyMs int64
}

// runHealthProbes 跑一轮四探针并落表（60s 节流）。由 scheduler.step 调用。
func (sc *Scheduler) runHealthProbes() {
	if sc.pg == nil || sc.s == nil || sc.s.m == nil {
		return
	}
	// C10-P2-3：显式错误通道——水位读错时跳过本轮、不推进 60s 水位。
	lastRaw, err := sc.readState(schedKeyHealthProbe)
	if err != nil {
		log.Printf("[health] 节流水位读取失败（跳过本轮，水位不推进）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(healthProbeInterval/time.Second) {
		return
	}
	_ = sc.pg.SetSchedState(schedKeyHealthProbe, strconv.FormatInt(now, 10))

	probes := sc.healthProbes()
	for _, r := range probes {
		if err := sc.pg.UpsertHealthStatus(r.Probe, r.OK, fmt.Sprintf("%s（%dms）", r.Detail, r.LatencyMs)); err != nil {
			log.Printf("[health] 探针结果落表失败 probe=%s: %v", r.Probe, err)
		}
		if !r.OK {
			log.Printf("[health] 探针异常 probe=%s detail=%s", r.Probe, r.Detail)
		}
	}
	// D-12-W2（0.15.151）：探针连续失败（阈值去抖）→ 运行中任务 env_failure
	// 立案（异常登记的确定性触发源②；去抖/去重/降级全在 exception_center.go）。
	sc.s.exceptionCenter().OnProbeResults(probes)
}

// healthProbes 跑四探针（各自独立失败：错误/panic 都收敛为本探针的 fail 结果）。
func (sc *Scheduler) healthProbes() []healthProbeResult {
	return []healthProbeResult{
		sc.runProbe("db", sc.probeDB),
		sc.runProbe("worker_pool", sc.probeWorkerPool),
		sc.runProbe("llm", sc.probeLLM),
		sc.runProbe("egress", sc.probeEgress),
	}
}

// runProbe 隔离单个探针的失败与 panic（卡面①：一个挂不影响其他）。
func (sc *Scheduler) runProbe(name string, fn func() (bool, string, int64)) (r healthProbeResult) {
	r.Probe = name
	defer func() {
		if rec := recover(); rec != nil {
			r = healthProbeResult{Probe: name, OK: false, Detail: fmt.Sprintf("探针 panic: %v", rec)}
		}
	}()
	r.OK, r.Detail, r.LatencyMs = fn()
	return r
}

// probeDB：SELECT 1 读延时 + 一次轻量写延时（调度状态 KV 的 UPSERT——真实写，
// 不是假写）。读写任一失败 = fail。
//
// 读侧必须走 QueryRow().Scan（Scan 自动关行）；曾经 `if _, err := pg.Query(...)`
// 把 *sql.Rows 整个丢弃——不迭代永不 EOF，连接只能等 GC 终结器回收。探针每 60s
// 一拍、每拍漏一条，封顶池（db.go SetMaxOpenConns）32 分钟耗干：pg_stat_activity
// 全连接 idle 但池视角全 checkout、新请求在 connRequest 无限排队（M-03 验证期
// 两次实测挂起，goroutine dump 全员 database/sql.(*DB).conn select）。
func (sc *Scheduler) probeDB() (ok bool, detail string, ms int64) {
	start := time.Now()
	var one int
	if err := sc.pg.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		return false, fmt.Sprintf("SELECT 1 失败: %v", err), time.Since(start).Milliseconds()
	}
	readMs := time.Since(start).Milliseconds()

	wstart := time.Now()
	if err := sc.pg.SetSchedState(healthDBWriteKey, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		return false, fmt.Sprintf("轻量写失败: %v（read=%dms）", err, readMs), readMs
	}
	writeMs := time.Since(wstart).Milliseconds()
	return true, fmt.Sprintf("read=%dms write=%dms", readMs, writeMs), readMs + writeMs
}

// probeWorkerPool：租约过期数（db.ExpiredLeases，D-05）——>0 意味着有 worker
// 死亡残留（回收器已把意图收回 open，任务不受损但池子曾失员）。
func (sc *Scheduler) probeWorkerPool() (ok bool, detail string, ms int64) {
	start := time.Now()
	expired, err := sc.pg.ExpiredLeases(100)
	ms = time.Since(start).Milliseconds()
	if err != nil {
		return false, fmt.Sprintf("过期租约扫描失败: %v", err), ms
	}
	if n := len(expired); n > 0 {
		return false, fmt.Sprintf("过期租约 %d 条（worker 失员残留，回收器已回 open）", n), ms
	}
	return true, "无过期租约", ms
}

// probeLLM：复用 llmpool health Registry（s.llmHealth，进程级共享，卡面核对
// 确认可读）——非排除成员全部熔断 = fail；未配置 LLM 视为正常（探针不因
// 「没用上」告警）。
func (sc *Scheduler) probeLLM() (ok bool, detail string, ms int64) {
	start := time.Now()
	profiles, err := sc.pg.ListProfiles()
	if err != nil {
		return false, fmt.Sprintf("LLM 配置读取失败: %v", err), time.Since(start).Milliseconds()
	}
	if len(profiles) == 0 {
		return true, "未配置 LLM（跳过健康判定）", time.Since(start).Milliseconds()
	}
	chain := 0
	tripped := 0
	for _, p := range profiles {
		if p.PoolExclude {
			continue // 不在轮询链的成员不参与健康判定
		}
		chain++
		if sc.s.llmHealth.IsOpen(p.ID) {
			tripped++
		}
	}
	ms = time.Since(start).Milliseconds()
	if chain == 0 {
		return true, "轮询链为空（全部成员被排除）", ms
	}
	if tripped >= chain {
		return false, fmt.Sprintf("轮询链成员全部熔断（%d/%d）", tripped, chain), ms
	}
	return true, fmt.Sprintf("链上成员 %d 个，熔断 %d 个", chain, tripped), ms
}

// probeEgress：只读回归探针（卡面②）——读范围判定入口对未归属任务（task 0）
// 的允许集，断言为空（「未归属拒绝」基线成立；TrafficScopeHosts 对 taskID<=0
// 返回平台范围默认空集）。绝不改策略、绝不发流量。
func (sc *Scheduler) probeEgress() (ok bool, detail string, ms int64) {
	start := time.Now()
	hosts, err := sc.pg.TrafficScopeHosts(0)
	ms = time.Since(start).Milliseconds()
	if err != nil {
		return false, fmt.Sprintf("范围判定读失败（fail-closed 契约下请求将被拒绝，但探针无法确认基线）: %v", err), ms
	}
	if len(hosts) != 0 {
		return false, fmt.Sprintf("未归属任务允许集非空（%d 个 host）——「未归属拒绝」基线漂移，需人工核查", len(hosts)), ms
	}
	return true, "未归属拒绝基线成立（允许集为空）", ms
}
