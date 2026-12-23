-- NOTIF-IDEM-1a（0.18.93）：通知投递的 (event_id, channel_id) 唯一身份。
-- schema 属主说明：schema.sql 是 RESERVED（属主另一单元），本单元 DDL 走独立
-- 幂等文件 + EnsureNotifyDeliverySchema（notify_teams / bg_task 同范式）。
--
-- 背景：fan-out 在同一事务里按事件行锁 + fanned_out 标记执行，正常情况下一个
-- 事件×一个渠道只插一行；但表上没有任何唯一约束，历史重复行会让同一机器人
-- 双发（CHANGELOG L-03 已登记，Gu 侧当时只能靠集合去重）。本文件做三件事：
--   1) 清理历史重复行（每组保留：sent 优先 → sent_at 最新 → attempts 最大 → id 最小），
--   2) 把被删行写进备份表（可追溯，不丢证据），
--   3) 建唯一索引（前导列同时充当 notification_events 级联删除缺失的外键索引）。
-- 清理只在唯一索引不存在时执行：索引建好后再跑本文件是纯 no-op。
-- 唯一键不消除「已发出但标记失败 → 重领重发」窗口（那由 uncertain 状态 +
-- 接收端按 delivery_id 去重解决，见后续子卡），它只提供稳定身份与防重复行。

CREATE TABLE IF NOT EXISTS notification_deliveries_dedup_backup (
    id              BIGINT,
    event_id        BIGINT,
    channel_id      BIGINT,
    state           TEXT,
    attempts        INTEGER,
    next_attempt_at TIMESTAMPTZ,
    last_error      TEXT,
    batch_id        BIGINT,
    created_at      TIMESTAMPTZ,
    sent_at         TIMESTAMPTZ,
    deduped_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    kept_id         BIGINT
);

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_indexes
    WHERE schemaname = 'public' AND indexname = 'uq_notification_deliveries_event_channel'
  ) THEN
    WITH ranked AS (
      SELECT id,
             first_value(id) OVER w AS kept_id,
             row_number()  OVER w AS rn
      FROM notification_deliveries
      WINDOW w AS (
        PARTITION BY event_id, channel_id
        ORDER BY (state = 'sent') DESC, sent_at DESC NULLS LAST, attempts DESC, id ASC
      )
    ), deleted AS (
      DELETE FROM notification_deliveries d
      USING ranked r
      WHERE d.id = r.id AND r.rn > 1
      RETURNING d.id, d.event_id, d.channel_id, d.state, d.attempts, d.next_attempt_at,
                d.last_error, d.batch_id, d.created_at, d.sent_at, r.kept_id
    )
    INSERT INTO notification_deliveries_dedup_backup
      (id, event_id, channel_id, state, attempts, next_attempt_at,
       last_error, batch_id, created_at, sent_at, deduped_at, kept_id)
    SELECT id, event_id, channel_id, state, attempts, next_attempt_at,
           last_error, batch_id, created_at, sent_at, now(), kept_id
    FROM deleted;
  END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS uq_notification_deliveries_event_channel
    ON notification_deliveries(event_id, channel_id);
