package voucherorder

import "time"

const (
	StreamOrderKey  = "stream:orders" // 订单消息队列
	StreamGroupName = "g1"            // 消费组名称

	LockOrderKey = "lock:order:" // 分布式锁的Redis key模板

	SeckillSuccess         = 0 // 秒杀成功
	SeckillNoStock         = 1 // 秒杀失败，库存不足
	SeckillRepeatedOrder   = 2 // 秒杀失败，重复下单
	SeckillNotReady        = 3
	SeckillNotStarted      = 4
	SeckillEnded           = 5
	SeckillDataError       = 6
	SeckillRedisError      = 7
	SeckillUnexpectedError = 8

	MaxRetries               = 3                    // 最大重试次数
	RetryKey                 = "stream:order:retry" // 重试计数的Redis key
	DeadStreamKey            = "stream:order:dead"  // 死信队列的Redis key
	PendingBatchSize         = 5                    // 每轮最多领取的待处理消息数
	DefaultConsumerBatchSize = 8                    // 新消息消费者单次最多读取与组批条数

	pendingScanInterval = time.Second
	pendingMinIdle      = 30 * time.Second
	orderLockTTL        = 10 * time.Second
	orderTxTimeout      = 5 * time.Second
	orderLookupTimeout  = 2 * time.Second
	orderRedisTimeout   = 2 * time.Second
)
