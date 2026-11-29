-- 攻击链续跳映射表（D-08-W1，0.15.137）。
--
-- 纪律（与 schema_worker_knowledge.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等（含种子），启动期由
--     EnsureChainHopsSchema 应用；scripts/db-role-bootstrap.sh 按
--     db/schema_*.sql glob 幂等应用，无需另登记。
--   - 本表是全局映射（不含 exploration_id）：类别→下一跳的静态知识，不是
--     任务的探索图数据。种子行随迁移幂等插入（ON CONFLICT DO NOTHING——人工
--     改过的行不会被重跑覆盖），可人工增删改。
--
-- 安全（卡面明示）：种子模板全部限定【验证】语义——只读元数据/枚举判断/
-- 无害标记/自有测试账号/探测请求；不含任何直接利用载荷。任何写/外带/
-- 持久化动作仍走 Tier 3 与 SoD 链（D-03/D-11 的档位与策略包说了算），
-- 续跳派发器本身绝不执行动作（W2）。enabled=false 行不派发（读侧过滤）。
--
-- 词汇（停止条件的核对结论，详见交付报告）：from_category 与 finding 的
-- vulnclass（模型自由文本）匹配；模型提示词已鼓励小写英文 token
-- （sqli/xss/ssrf 在例表原文中）。大小写/别名归一方案在派发器侧（W2
-- findingCategory）落实现——本表只存规范词，不做匹配。

CREATE TABLE IF NOT EXISTS chain_hops (
    id               BIGSERIAL PRIMARY KEY,
    from_category    TEXT   NOT NULL,
    to_kind          TEXT   NOT NULL,
    to_template      TEXT   NOT NULL,
    min_severity     TEXT   NOT NULL DEFAULT 'high',  -- critical 自动包含（W2 判定）
    min_impact_level INT    NOT NULL DEFAULT 0,       -- 0=不限；C-04 的 L1–L4
    max_hops         INT    NOT NULL DEFAULT 3,       -- 防环上限（hop_depth ≥ 即停）
    enabled          BOOLEAN NOT NULL DEFAULT TRUE,
    UNIQUE (from_category, to_kind));

-- 种子六条（卡面原文，全部验证语义模板；占位符 {asset} {param} 由 W2 渲染）。
INSERT INTO chain_hops (from_category, to_kind, to_template) VALUES
  ('sqli','exploit','对 {asset} 的 {param} 做数据外带验证（带外/延时），只读目标库的元数据规模，不批量拖库'),
  ('sqli','recon','用已确认的注入点枚举 {asset} 的登录态与会话机制，判断能否横向'),
  ('upload','exploit','验证 {asset} 的上传点是否可落地可执行文件（只写无害标记文件，不留 webshell）'),
  ('upload','verify','复核上传落地文件的访问路径与权限，确认是否构成 webshell 条件'),
  ('xss','exploit','验证 {asset} 的反射/存储 XSS 是否可带出会话凭证（只测自有测试账号）'),
  ('ssrf','exploit','验证 {asset} 的 SSRF 是否可达内网元数据地址（只发探测请求，不读敏感内容）')
ON CONFLICT (from_category, to_kind) DO NOTHING;
