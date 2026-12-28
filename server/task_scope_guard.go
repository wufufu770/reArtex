package server

// 本文件是【平台 API 侧写路径的判定闸门】—— 通道一致性的落点。
//
// 为什么需要它：权限判定此前只发生在【工具面】（agent 的工具调用），不发生在
// 【副作用发生处】。同一个副作用换个通道发生，判定就漂移了：工具面拒绝的请求，
// 换成 curl 调本机 API 就通过了。
//
// 覆盖的入口（研究笔记 §35 逐条核对路由表后实测出来的、真正能扩权的 API 写入口）：
//
//	POST   /api/tasks/{id}/scope                        → 资产拦截闸门（EvaluateAssetGate，人工侧）
//	DELETE /api/tasks/{id}/scope/{sid}                  → 归属判定（收窄侧）
//	POST   /api/tasks/{id}/assets                       → 资产闸门 + 范围注入视图
//	POST/PUT/DELETE /api/tasks/{id}/intercept-rules(+/toggle) → 命令级安全控制保护
//
// 三条纪律：
//
//  1. **复用工具面的判定代码路径**，不另写一份 —— 两份实现会漂移，比只有一份更坏。
//     能直接调工具面用的那个函数就调它（EvaluateAssetGate / CheckAssetsIntercept /
//     ScopedAssetIDs），判定语义与拒绝理由因此逐字一致。
//  2. **判定失败一律拒绝**（fail closed）：范围查不到、规则读不到、策略读不到、
//     候选解析失败/未知 kind，都必须拒绝，绝不「出错就放行」。
//  3. **操作者侧与 agent 侧必须分得开**（详见下方各闸门的注释）：
//     操作者声明走 AddManualScope / AddTaskScopeAsset（落库 source='manual'，
//     不受 agent 扩权上限约束）；agent 侧走 AddAgentScope（source='agent'，
//     受 kind 白名单 + 扩权条数上限约束）。但**两侧都不可绕过资产拦截闸门**——
//     /scope 写成 manual 也不得让 action=block 命中的目标通过。
import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// 1. 任务范围写入：POST /api/tasks/{id}/scope
// =====================================================================

// taskScopeAddRequest 是「给任务加一条范围」的入参（kind/value/reason 三字段一体）。
type taskScopeAddRequest struct {
	Kind   string
	Value  string
	Reason string
}

// guardTaskScopeAdd 是「给任务加一条范围」的判定闸门——由 server.go 的
// taskScopeAdd 在 AddManualScope 写库之前强制调用（不再是死代码）。
//
// **与工具面/资产面同一道闸门**：无论人工或 agent 侧声明范围，只要候选目标命中
// action=block（或存在任务级白名单而不在允许范围），一律按 EvaluateAssetGate
// 的同一句理由拒绝；与 POST /api/tasks/{id}/assets 的 scope 分支共用
// guardTaskScopeInputs，判定语义与拒绝理由逐字一致。
//
// **operator vs agent**：这条入口属于【操作者侧】通道（db.AddManualScope，
// 落库 source='manual'，不受 agent 扩权上限/kind 白名单约束，也不吃 agent
// 的扩张预算——人工设范围是授权决定本身）。之前注释把它判为 agent 侧、
// 调用 AddAgentScope 却没有任何生产调用点，导致 /scope 绕过了资产拦截闸；
// 本闸门只补拦截闸，不引入 agent 预算约束。
//
// **失败即拒绝**：候选解析失败、未知 kind、规则读不到一律 fail-closed 拒绝。
func (s *Server) guardTaskScopeAdd(as *db.AssetStore, taskID int64, req taskScopeAddRequest) error {
	if as == nil {
		return errors.New("资产库未启用")
	}
	return s.guardTaskScopeInputs(as, taskID, []db.ScopeInput{
		{Kind: strings.TrimSpace(req.Kind), Value: req.Value},
	})
}

// =====================================================================
// 2. 任务范围删除：DELETE /api/tasks/{id}/scope/{sid}
// =====================================================================

// guardTaskScopeDelete 是「删一条任务范围行」的判定闸门。
//
// 删除是**收窄**范围的动作（不产生扩权），但它有两处必须判：
//
//   - **归属判定**：要删的行必须属于【本任务自己的】范围集合。继承自来源任务的行
//     （scopeTargetCTE 的 context_tasks 口径）与别的任务的行都不属于本任务，
//     删它们等于跨任务改授权边界。判定走 db.ListTaskScope —— 它只取
//     `WHERE ts.task_id=$1`，即本任务自己的行。
//   - **fail closed**：归属查询失败 ⇒ 拒绝（不是「查不到就当可以删」）。
//
// 真正的删除仍走 db.DeleteTaskScope —— 它的 SQL 自带 `AND task_id=$2`，
// 与归属判定形成双保险：即便归属判定被绕过，删除也碰不到别的任务的行。
//
// **operator vs agent**：操作者侧（收窄动作，不吃 agent 的扩权预算，也不放宽
// 任何授权边界），但不允许跨任务删除。
func (s *Server) guardTaskScopeDelete(as *db.AssetStore, taskID, scopeID int64) (bool, error) {
	if as == nil {
		return false, errors.New("资产库未启用")
	}
	rows, err := as.ListTaskScope(taskID)
	if err != nil {
		// 归属判定读不到 ⇒ fail closed：拒绝删除。
		return false, fmt.Errorf("查询任务范围行失败，已拒绝删除: %w", err)
	}
	owned := false
	for _, row := range rows {
		if row.ID == scopeID {
			owned = true
			break
		}
	}
	if !owned {
		// 不是本任务自己的行（含继承自来源任务的行）⇒ 不删。
		return false, nil
	}
	return as.DeleteTaskScope(taskID, scopeID)
}

// =====================================================================
// 3. 任务资产挂载：POST /api/tasks/{id}/assets
// =====================================================================

// errTaskAssetGateDenied 标记「命中资产闸门」—— 与工具面同一套闸门判定拒绝。
var errTaskAssetGateDenied = errors.New("资产未通过任务测试范围校验")

// errTaskAssetOutOfScope 标记「资产不在任务的有效范围内」。
var errTaskAssetOutOfScope = errors.New("资产不在本任务的有效范围内")

// guardTaskAssetAttach 是「把资产挂到任务上」的判定闸门。
//
// **判定一：资产闸门（先拦截后允许）** —— 与工具面 insert_assets 同一套规则。
// 复用 db.(*AssetStore).CheckAssetsIntercept（agent/tools.go 的意图锚点校验用的
// 就是它，内部走 db.EvaluateAssetGate）；拒绝理由沿用同一条命中原因。
//
// **判定二：范围注入视图** —— 挂上去的资产必须落在【本任务的有效范围】里。
//
// 为什么这条必须有：assets.task_ids 是「链接视图」，task_scope 才是 agent 的
// 「范围视图」（scopeTargetCTE 只读 task_scope）。挂一个范围外的资产进来，
// 会让这个任务多出一个可达目标（db.HostsByTaskWithSources 读 task_ids），
// 却不在它声明的授权边界内 —— 这正是「挂资产」这条通道能扩权的原因。
//
// 为什么必须用范围注入视图（db.ScopedAssetIDs，内部走 db.ScopeFragmentFor）
// 而不是全局资产查询：全局查询会让**范围外**的资产混进判定，判定就等于没做。
// 这是安全前提，不是性能选择。
//
// **operator vs agent**：这条入口是【操作者侧】通道（它的库侧对应物是
// db.AddTaskScopeAsset / db.RegisterTaskAssetScopes，落库 source='manual'，
// 按设计不受 agent 扩权上限约束），但**不跳过**上面两道判定。
func (s *Server) guardTaskAssetAttach(as *db.AssetStore, taskID int64, assetIDs []int64) error {
	if as == nil {
		return errors.New("资产库未启用")
	}
	ids := make([]int64, 0, len(assetIDs))
	seen := make(map[int64]struct{}, len(assetIDs))
	for _, id := range assetIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	// 判定一：资产闸门。
	hits, err := as.CheckAssetsIntercept(taskID, ids)
	if err != nil {
		// 规则读不到 ⇒ fail closed：拒绝挂载。
		return fmt.Errorf("%w：读取拦截规则失败，已拒绝挂载: %w", errTaskAssetGateDenied, err)
	}
	if len(hits) > 0 {
		var b strings.Builder
		for _, hit := range hits {
			fmt.Fprintf(&b, "\n - %s", hit.Describe())
		}
		return fmt.Errorf("%w，已拒绝挂载：%s", errTaskAssetGateDenied, b.String())
	}
	// 判定二：范围注入视图。
	inScope, err := as.ScopedAssetIDs(taskID, ids)
	if err != nil {
		// 范围判定失败 ⇒ fail closed：拒绝挂载。
		return fmt.Errorf("%w：范围判定失败，已拒绝挂载: %w", errTaskAssetOutOfScope, err)
	}
	if len(inScope) != len(ids) {
		return fmt.Errorf("%w：%d 个资产不在本任务的有效范围内，已拒绝挂载（挂载会把范围外的目标带进任务）",
			errTaskAssetOutOfScope, len(ids)-len(inScope))
	}
	return nil
}

// guardScopePlan 是一条拟写入范围在 scopeTargetCTE 口径下的归一化形态。
//
// 闸门判定对象不是「声明串代表的那个点」，而是【这条范围行一旦落库将拉入的
// 有效资产集】：root_domain 拉入全部 a.root_domain=domain 的子域/服务/端点，
// company 拉入全部 a.company_id=company_id 的资产，ip/cidr 覆盖 net 内的
// a.ip 与 IP 字面量 a.domain，icp 拉入备案号相等的资产，subdomain 精确相等。
// 声明串本身仍作为一层候选过 EvaluateAssetGate（保证精确命中时理由逐字一致）。
type guardScopePlan struct {
	kind      string // 归一化 task_scope.kind（与 scopeTargetCTE 的 join 分支同名）
	companyID int64
	domain    string
	net       string
	value     string

	domains []string // 声明串侧的域名候选（工具面 EvaluateAssetGate 口径）
	ips     []string // 声明串侧的裸 IP 候选（exact_ip / fuzzy_ip 按字面匹配）
	roots   []string // 本范围覆盖的域名子树根（exact_domain / fuzzy_domain 根域关系）
	nets    []string // 本范围覆盖的 CIDR（cidr 重叠判定）
}

// guardTaskScopeInputs 是「登记一批范围规则到任务」（POST /api/tasks/{id}/assets 的
// scope 分支，以及 POST /api/tasks/{id}/scope 的共用闸门）的判定闸门。
//
// 三层判定，任一层不通过即整批拒绝（判定在 AddManualScope / RegisterTaskAssetScopes
// 写库之前，因此被拒批次零落库）：
//
//  1. 每条声明串候选各自过工具面同一道 EvaluateAssetGate（拒绝理由逐字一致，
//     不允许同批 allow 候选夹带未命中 allow 的候选）；
//  2. 范围展开关系检查：启用中的 exact_domain/fuzzy_domain block 规则与拟声明
//     根域的关系、cidr block 规则与拟声明网段的重叠（即使相关资产尚未落库，
//     也不能先圈下一块必然拉入被拦目标的范围）；
//  3. 按 db.scopeTargetCTE 同谓词干跑拟写入范围的有效资产集，将全部 asset id
//     交给工具面的 CheckAssetsIntercept 过同一道闸门（company 全部资产、
//     root_domain 全部子域、cidr 覆盖 IP）。
//
// 规则集口径与工具面一致：拦截规则 = 全局 ∪ 任务级 block；允许规则 = 任务级 allow。
// 解析失败 / 未知 kind / 干跑失败一律 fail-closed 拒绝；人工侧不吃 agent 扩权预算。
func (s *Server) guardTaskScopeInputs(as *db.AssetStore, taskID int64, inputs []db.ScopeInput) error {
	if as == nil {
		return errors.New("资产库未启用")
	}
	blockRules, err := as.ListAssetInterceptRules()
	if err != nil {
		return fmt.Errorf("%w：读取拦截规则失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
	}
	var allowRules []db.AssetInterceptRule
	if taskID > 0 {
		taskBlock, taskAllow, err := as.TaskInterceptRulesSplit(taskID)
		if err != nil {
			return fmt.Errorf("%w：读取任务拦截规则失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
		}
		blockRules = append(blockRules, taskBlock...)
		allowRules = taskAllow
	}

	plans := make([]guardScopePlan, 0, len(inputs))
	for i, input := range inputs {
		p, perr := guardScopeFromInput(as, input)
		if perr != nil {
			return fmt.Errorf("%w：第 %d 条范围无效: %v", errTaskAssetGateDenied, i+1, perr)
		}
		plans = append(plans, p)
		// 第 1 层必须逐条判定：把整批候选拼成一份再调 EvaluateAssetGate，
		// 会让命中 allow 的候选把同批未命中 allow 的候选一起夹带放行（整批放行）。
		// 逐条按 p.domains,p.ips 判定并保留原有理由文案顺序（先 block 后 allow），
		// 任一条未过即整批拒绝（写库尚未发生 ⇒ 零落库）。
		if decision := db.EvaluateAssetGate(blockRules, allowRules, p.domains, p.ips, nil); !decision.Allowed {
			return fmt.Errorf("%w：%s，已拒绝登记范围", errTaskAssetGateDenied, decision.Reason)
		}
	}
	for _, p := range plans {
		for _, r := range blockRules {
			if guardScopeRangeHitsBlockRule(p, r) {
				return fmt.Errorf("%w：%s（范围展开将拉入被拦截目标），已拒绝登记范围",
					errTaskAssetGateDenied, r.Reason())
			}
		}
	}
	return s.guardProspectiveScopeAssets(as, taskID, plans)
}

// guardScopeFromInput 把一条声明解析成归一化的范围行与展开候选。
// 解析失败 / 未知 kind 一律返回错误，由调用方 fail-closed 拒绝。
func guardScopeFromInput(as *db.AssetStore, input db.ScopeInput) (guardScopePlan, error) {
	kind := strings.ToLower(strings.TrimSpace(input.Kind))
	switch kind {
	case "subdomain", "root_domain":
		// 与 db.parseTaskScope 同口径：DomainKey(stripHostPort(value))；
		// root_domain 再归一化到 eTLD+1。
		d := db.DomainKey(guardStripHostPort(input.Value))
		if d == "" {
			return guardScopePlan{}, fmt.Errorf("无效域名: %s", input.Value)
		}
		p := guardScopePlan{domains: []string{d}}
		if kind == "root_domain" {
			root, _ := db.RootDomain(d)
			if root == "" {
				root = d
			}
			p.kind, p.domain = "root_domain", root
			p.roots = []string{root}
			p.domains = appendUnique(p.domains, root)
		} else {
			p.kind, p.domain = "subdomain", d
		}
		return p, nil
	case "company":
		// company 的授权边界是该企业的全部资产（scopeTargetCTE: a.company_id=ts.company_id），
		// 不是只代表企业范围规则里的那一个域名/IP 字面量。
		store := as.Companies()
		if store == nil {
			return guardScopePlan{}, errors.New("company store 未启用")
		}
		val := strings.TrimSpace(input.Value)
		if val == "" {
			return guardScopePlan{}, errors.New("company 不能为空")
		}
		var comp *db.Company
		var err error
		if id, e := strconv.ParseInt(val, 10, 64); e == nil {
			comp, err = store.GetCompany(id)
		} else {
			comp, err = store.GetCompanyByName(val)
		}
		if err != nil {
			return guardScopePlan{}, err
		}
		if comp == nil {
			return guardScopePlan{}, fmt.Errorf("company 不存在: %s", val)
		}
		rules, rerr := store.GetScope(comp.ID)
		if rerr != nil {
			return guardScopePlan{}, rerr
		}
		p := guardScopePlan{kind: "company", companyID: comp.ID}
		for _, rule := range rules {
			if d := strings.TrimSpace(rule.Domain); d != "" {
				d = strings.ToLower(d)
				p.domains = appendUnique(p.domains, d)
				p.roots = appendUnique(p.roots, d)
			}
			if ip := bareIP(rule.Net); ip != "" {
				p.ips = appendUnique(p.ips, ip)
			}
			if _, ipnet, err := net.ParseCIDR(strings.TrimSpace(rule.Net)); err == nil {
				p.nets = appendUnique(p.nets, ipnet.String())
			}
		}
		return p, nil
	}
	parsed, perr := db.ParseScopeInput(input)
	if perr != nil {
		return guardScopePlan{}, perr
	}
	switch parsed.Kind {
	case "domain":
		// /assets scope 分支的 domain 落库为 root_domain（见 RegisterTaskAssetScopes）。
		return guardScopePlan{
			kind: "root_domain", domain: parsed.Domain,
			domains: []string{parsed.Domain}, roots: []string{parsed.Domain},
		}, nil
	case "ip", "cidr":
		_, ipnet, err := net.ParseCIDR(parsed.Net)
		if err != nil {
			return guardScopePlan{}, err
		}
		// exact_ip / fuzzy_ip 按字面匹配 ⇒ 候选必须是裸 IP，网段本身进 nets 做重叠判定。
		return guardScopePlan{
			kind: parsed.Kind, net: ipnet.String(),
			ips: []string{bareIP(parsed.Net)}, nets: []string{ipnet.String()},
		}, nil
	case "icp", "keyword":
		// keyword 在 scopeTargetCTE 中不直接匹配资产；icp 走下面的干跑谓词。
		return guardScopePlan{kind: parsed.Kind, value: parsed.Value}, nil
	default:
		return guardScopePlan{}, fmt.Errorf("不支持的范围类型: %s", kind)
	}
}

// scopeTargetPredicate 返回与 db.scopeTargetCTE 逐条对应的「单条拟写入范围」谓词，
// 用于不落库地干跑该范围将拉入的有效资产集。
func (p guardScopePlan) scopeTargetPredicate() (string, any, bool) {
	switch p.kind {
	case "company":
		return "a.company_id = $1", p.companyID, true
	case "root_domain":
		return "a.root_domain = $1", p.domain, true
	case "subdomain":
		return "a.domain = $1", p.domain, true
	case "ip", "cidr":
		return "($1::cidr >>= try_inet(a.ip) OR $1::cidr >>= try_inet(a.domain))", p.net, true
	case "icp":
		return `(lower(regexp_replace(COALESCE(a.icp,''), '[[:space:]]+', '', 'g')) = $1` +
			` OR lower(regexp_replace(COALESCE(a.app_icp,''), '[[:space:]]+', '', 'g')) = $1)`, p.value, true
	default:
		return "", nil, false
	}
}

// guardProspectiveScopeAssets 按 scopeTargetCTE 干跑拟写入的有效资产集，并统一过
// 工具面 CheckAssetsIntercept（内部调用 EvaluateAssetGate）；干跑失败一律 fail-closed。
func (s *Server) guardProspectiveScopeAssets(as *db.AssetStore, taskID int64, plans []guardScopePlan) error {
	if s.m == nil || s.m.pg == nil {
		return fmt.Errorf("%w：资产库连接不可用，无法干跑有效范围资产集，已拒绝登记范围", errTaskAssetGateDenied)
	}
	seen := make(map[int64]struct{})
	var ids []int64
	for _, p := range plans {
		predicate, arg, ok := p.scopeTargetPredicate()
		if !ok {
			continue
		}
		rows, err := s.m.pg.Query(`SELECT a.id FROM assets a WHERE `+predicate, arg)
		if err != nil {
			return fmt.Errorf("%w：干跑范围有效资产集失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("%w：干跑范围有效资产集读取失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("%w：干跑范围有效资产集读取失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
		}
		_ = rows.Close()
	}
	if len(ids) == 0 {
		return nil
	}
	hits, err := as.CheckAssetsIntercept(taskID, ids)
	if err != nil {
		return fmt.Errorf("%w：读取拦截规则失败，已拒绝登记范围: %w", errTaskAssetGateDenied, err)
	}
	if len(hits) > 0 {
		var b strings.Builder
		for _, hit := range hits {
			fmt.Fprintf(&b, "\n - %s", hit.Describe())
		}
		return fmt.Errorf("%w：拟登记范围将拉入被拦截资产，已拒绝登记范围：%s",
			errTaskAssetGateDenied, b.String())
	}
	return nil
}

// guardScopeRangeHitsBlockRule 检查一条拟声明范围与启用中的 block 规则的展开关系：
//   - exact_domain / fuzzy_domain：规则模式落在根域子树内或与根域有包含关系；
//   - cidr / exact_ip / fuzzy_ip：拟声明网段与拦截网段重叠或包含拦截 IP。
//
// 这一层保证「资产尚未落库」时也不能先圈下必然拉入被拦截目标的范围。
func guardScopeRangeHitsBlockRule(p guardScopePlan, r db.AssetInterceptRule) bool {
	if !r.Enabled || (r.Action != "" && r.Action != "block") {
		return false
	}
	pat := strings.TrimSpace(r.Pattern)
	if pat == "" {
		return false
	}
	switch r.Kind {
	case "exact_domain":
		lp := strings.ToLower(pat)
		for _, root := range p.roots {
			lr := strings.ToLower(root)
			if lr != "" && (lp == lr || strings.HasSuffix(lp, "."+lr)) {
				return true
			}
		}
	case "fuzzy_domain":
		lp := strings.ToLower(pat)
		for _, root := range p.roots {
			lr := strings.ToLower(root)
			if lr == "" {
				continue
			}
			// 根域本身命中模糊模式，或模糊模式落在根域子树内 / 覆盖根域。
			if strings.Contains(lr, lp) || strings.HasSuffix(lp, "."+lr) || strings.Contains(lp, lr) {
				return true
			}
		}
	case "cidr":
		_, blockNet, err := net.ParseCIDR(pat)
		if err != nil {
			return false
		}
		for _, netText := range p.nets {
			_, scopeNet, err := net.ParseCIDR(netText)
			if err == nil && cidrNetOverlaps(scopeNet, blockNet) {
				return true
			}
		}
	case "exact_ip", "fuzzy_ip":
		for _, netText := range p.nets {
			_, scopeNet, err := net.ParseCIDR(netText)
			if err != nil {
				continue
			}
			if r.Kind == "exact_ip" {
				if pip := net.ParseIP(pat); pip != nil && scopeNet.Contains(pip) {
					return true
				}
			} else if strings.Contains(scopeNet.IP.String(), pat) {
				return true
			}
		}
	}
	return false
}

func cidrNetOverlaps(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	if (a.IP.To4() != nil) != (b.IP.To4() != nil) {
		return false
	}
	return a.Contains(b.IP) || b.Contains(a.IP)
}

func guardStripHostPort(v string) string {
	v = strings.TrimSpace(v)
	if host, _, err := net.SplitHostPort(v); err == nil {
		return host
	}
	return v
}

func appendUnique(dst []string, v string) []string {
	if v == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == v {
			return dst
		}
	}
	return append(dst, v)
}

// bareIP 把 CIDR 文本还原成裸 IP（"1.2.3.4/32" → "1.2.3.4"）。
// 解析不出来返回空串。
func bareIP(netText string) string {
	text := strings.TrimSpace(netText)
	if text == "" {
		return ""
	}
	if ip, _, err := net.ParseCIDR(text); err == nil {
		return ip.String()
	}
	if ip := net.ParseIP(text); ip != nil {
		return ip.String()
	}
	return ""
}

// =====================================================================
// 4. 任务级拦截规则：POST/PUT/DELETE /api/tasks/{id}/intercept-rules(+toggle)
// =====================================================================

var (
	// errTaskCommandRuleProtected：命令级拦截规则是任务的安全控制本身。
	//
	// 证据保全策略装的命令级规则（db.TaskCommandRuleKind = "command_regex"）拦的是
	// 「改日志 / 清历史 / 抽 journal」这类会毁掉取证证据的工具调用。工具面**没有**
	// 任何写面能改它们 ⇒ 按通道一致性，API 侧也不能提供更弱的写面：
	// 改写 / 停用 / 删除一条命令级规则 = 拆掉安全控制。
	errTaskCommandRuleProtected = errors.New("命令级拦截规则是任务的安全控制（证据保全策略），不能通过接口新建、改写或删除")
	// errTaskInterceptRuleNotFound：目标任务下没有这条规则。
	errTaskInterceptRuleNotFound = errors.New("任务级拦截规则不存在")
)

// guardTaskInterceptRuleCreate 判定「新建一条任务级拦截规则」是否允许。
//
// 命令级规则（command_regex）只能由平台的证据保全策略安装
// （db.AddTaskInterceptRule —— 它会先编译正则，装不上就不装：一条编译不过的
// 正则会被拦截器静默跳过，「装上了却不生效」比没装更坏）。因此通用规则 CRUD
// 不接受命令级 kind。
func guardTaskInterceptRuleCreate(req *taskInterceptRuleReq) error {
	if strings.TrimSpace(req.Kind) == db.TaskCommandRuleKind {
		return errTaskCommandRuleProtected
	}
	return nil
}

// guardTaskInterceptRuleMutate 判定「改写 / 删除一条任务级拦截规则」是否允许。
//
// 判定的对象是【规则本身是不是安全控制】：命令级规则一律拒绝改写与删除
// （改写可以顺手把 kind 改成资产级、可以停用它、可以换掉它的正则 —— 三条都是
// 拆安全控制）。资产级规则（域名/IP/URL/CIDR 的拦截与允许）是操作者自己的
// 测试范围声明，放行。
//
// fail closed：规则读不到 ⇒ 拒绝（不能因为「查不到这条规则是什么」就放行改动）。
func (s *Server) guardTaskInterceptRuleMutate(as *db.AssetStore, taskID, ruleID int64) error {
	rule, found, err := findTaskInterceptRule(as, taskID, ruleID)
	if err != nil {
		return fmt.Errorf("读取任务拦截规则失败，已拒绝修改: %w", err)
	}
	if !found {
		return errTaskInterceptRuleNotFound
	}
	if rule.Kind == db.TaskCommandRuleKind {
		return errTaskCommandRuleProtected
	}
	return nil
}

// guardTaskInterceptRuleToggle 判定「启用 / 停用一条任务级拦截规则」是否允许。
//
// 停用命令级规则 = 拆安全控制 ⇒ 拒绝；启用（加固方向）放行。
// 资产级规则的启停是操作者自己的范围声明，放行。
func (s *Server) guardTaskInterceptRuleToggle(as *db.AssetStore, taskID, ruleID int64, enabled bool) error {
	if enabled {
		// 启用只会让规则更严 ⇒ 只校验规则归属（不存在的规则没有可启用的对象）。
		_, found, err := findTaskInterceptRule(as, taskID, ruleID)
		if err != nil {
			return fmt.Errorf("读取任务拦截规则失败，已拒绝修改: %w", err)
		}
		if !found {
			return errTaskInterceptRuleNotFound
		}
		return nil
	}
	return s.guardTaskInterceptRuleMutate(as, taskID, ruleID)
}

// findTaskInterceptRule 在任务的规则集合里按 id 找一条规则。
//
// 走的是列表接口那一条读路径（db.ListTaskInterceptRules）：它按 task_id 取，
// 因此别的任务的规则天然查不到 ⇒ 跨任务改规则在这里就被挡住。
func findTaskInterceptRule(as *db.AssetStore, taskID, ruleID int64) (db.AssetInterceptRule, bool, error) {
	if as == nil {
		return db.AssetInterceptRule{}, false, errors.New("资产库未启用")
	}
	rules, err := as.ListTaskInterceptRules(taskID)
	if err != nil {
		return db.AssetInterceptRule{}, false, err
	}
	for _, rule := range rules {
		if rule.ID == ruleID {
			return rule, true, nil
		}
	}
	return db.AssetInterceptRule{}, false, nil
}
