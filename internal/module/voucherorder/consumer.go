package voucherorder

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"dianping/pkg/errmsg"

	"github.com/redis/go-redis/v9"
)

// 只允许当前 PEL 所有者更新计数或结束投递。必须先写死信再 ACK；脚本重试时已 ACK 的消息不会再写死信。
var settleOrderScript = redis.NewScript(`
local stream, retry, dead = KEYS[1], KEYS[2], KEYS[3]
local group, consumer, id, action = ARGV[1], ARGV[2], ARGV[3], ARGV[4]
local pending = redis.call('XPENDING', stream, group, id, id, 1)
if #pending == 0 or pending[1][2] ~= consumer then
    return 0
end

if action == 'retry' then
    return redis.call('HINCRBY', retry, id, 1)
end
if action == 'dead' then
    redis.call('XADD', dead, '*',
        'original_id', id,
        'user_id', ARGV[5],
        'voucher_id', ARGV[6],
        'order_id', ARGV[7],
        'error', ARGV[8],
        'retry_count', ARGV[9],
        'moved_at', ARGV[10],
        'payload', ARGV[11])
end

if redis.call('XACK', stream, group, id) == 0 then
    return 0
end
local cleanup = redis.pcall('HDEL', retry, id)
if type(cleanup) == 'table' and cleanup.err then
    return -1
end
return 1
`)

func (s *Service) consumeNewMessages(ctx context.Context, consumer string) {
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*orderRedisTimeout)
		streams, err := s.rdb.XReadGroup(readCtx, &redis.XReadGroupArgs{
			Group:    StreamGroupName,
			Consumer: consumer,
			Streams:  []string{StreamOrderKey, ">"},
			Count:    1,
			Block:    orderRedisTimeout,
		}).Result()
		cancel()
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			log.Printf("[voucherorder] 读取 Stream 新消息失败: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pendingScanInterval):
			}
			continue
		}
		for _, stream := range streams {
			for _, msg := range stream.Messages {
				s.processMessage(ctx, consumer, msg)
			}
		}
	}
}

func (s *Service) consumePendingMessages(ctx context.Context, consumer string) {
	ticker := time.NewTicker(pendingScanInterval)
	defer ticker.Stop()
	cursor := "0-0"
	for ctx.Err() == nil {
		cursor = s.processPendingList(ctx, consumer, cursor)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) processPendingList(ctx context.Context, consumer, cursor string) string {
	for i := 0; i < PendingBatchSize && ctx.Err() == nil; i++ {
		claimCtx, cancel := context.WithTimeout(ctx, orderRedisTimeout)
		messages, next, err := s.rdb.XAutoClaim(claimCtx, &redis.XAutoClaimArgs{
			Stream:   StreamOrderKey,
			Group:    StreamGroupName,
			Consumer: consumer,
			MinIdle:  pendingMinIdle,
			Start:    cursor,
			Count:    1,
		}).Result()
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("[voucherorder] 领取 pending 消息失败: %v", err)
			}
			break
		}
		for _, msg := range messages {
			s.processMessage(ctx, consumer, msg)
		}
		cursor = next
		if cursor == "0-0" {
			break
		}
	}
	return cursor
}

func (s *Service) processMessage(ctx context.Context, consumer string, msg redis.XMessage) {
	if ctx.Err() != nil {
		return
	}
	order := ParseMessage(msg.Values)
	if order == nil {
		s.moveToDLQ(ctx, consumer, msg, &errmsg.ErrInvalidParam, -1)
		return
	}

	err := s.HandleVoucherOrder(ctx, order)
	if ctx.Err() != nil {
		return
	}
	switch {
	case err == nil:
		s.settleOrder(ctx, consumer, msg.ID, "ack")
		return
	case errors.Is(err, errOrderBusy), errors.Is(err, errOrderStateUnknown):
		log.Printf("[voucherorder] 消息 %s 订单 %d 保留在 PEL: %v", msg.ID, order.ID, err)
		return
	case errors.Is(err, errOrderIDCollision), errors.Is(err, errOrderConflict), errors.Is(err, &errmsg.ErrNoStock):
		s.moveToDLQ(ctx, consumer, msg, err, -1)
		return
	}

	attempts := s.settleOrder(ctx, consumer, msg.ID, "retry")
	if attempts <= 0 {
		return
	}
	if attempts <= MaxRetries {
		log.Printf("[voucherorder] 消息 %s 订单 %d 第 %d 次处理失败，等待重试: %v", msg.ID, order.ID, attempts, err)
		return
	}

	// ACK 丢失后也可能遇到 Redis 或 DB 错误。耗尽重试前再确认订单是否已落库。
	lookupCtx, cancel := context.WithTimeout(ctx, orderLookupTimeout)
	defer cancel()
	committed, lookupErr := s.orderCommitted(lookupCtx, order)
	switch {
	case committed:
		s.settleOrder(ctx, consumer, msg.ID, "ack")
	case errors.Is(lookupErr, errOrderIDCollision):
		s.moveToDLQ(ctx, consumer, msg, lookupErr, attempts)
	case lookupErr != nil:
		log.Printf("[voucherorder] 消息 %s 无法确认订单 %d，保留在 PEL: %v", msg.ID, order.ID, lookupErr)
	default:
		s.moveToDLQ(ctx, consumer, msg, err, attempts)
	}
}

func (s *Service) settleOrder(ctx context.Context, consumer, msgID, action string, fields ...interface{}) int64 {
	ctx, cancel := context.WithTimeout(ctx, orderRedisTimeout)
	defer cancel()
	args := append([]interface{}{StreamGroupName, consumer, msgID, action}, fields...)
	result, err := settleOrderScript.Run(ctx, s.rdb, []string{StreamOrderKey, RetryKey, DeadStreamKey}, args...).Int64()
	if err != nil {
		log.Printf("[voucherorder] 消息 %s 执行 %s 失败: %v", msgID, action, err)
		return 0
	}
	if result < 0 {
		log.Printf("[voucherorder] 消息 %s 已确认，但清理重试计数失败", msgID)
	}
	return result
}

func (s *Service) moveToDLQ(ctx context.Context, consumer string, msg redis.XMessage, err error, attempts int64) {
	payload, marshalErr := json.Marshal(msg.Values)
	if marshalErr != nil {
		log.Printf("[voucherorder] 消息 %s 无法序列化原始数据，保留在 PEL: %v", msg.ID, marshalErr)
		return
	}
	result := s.settleOrder(ctx, consumer, msg.ID, "dead",
		strVal(msg.Values["user_id"]), strVal(msg.Values["voucher_id"]), strVal(msg.Values["order_id"]),
		err.Error(), attempts, time.Now().Unix(), string(payload))
	if result != 0 {
		log.Printf("[voucherorder] 消息 %s 已加入 DLQ: %v", msg.ID, err)
	}
}
