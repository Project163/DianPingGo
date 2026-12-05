package voucherorder

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"

	"dianping/internal/module/seckillvoucher"
	"dianping/internal/tx"
	"dianping/pkg/errmsg"
	"dianping/pkg/idgen"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type VoucherOrderRepository interface {
	CreateVoucherOrder(ctx context.Context, order *VoucherOrder) error
	CreateVoucherOrders(ctx context.Context, orders []*VoucherOrder) error
	CountByUserAndVoucher(ctx context.Context, userID uint64, voucherID uint64) (int64, error)
	GetVoucherOrderByID(ctx context.Context, orderID uint64) (*VoucherOrder, error)
	GetVoucherOrdersByIDs(ctx context.Context, orderIDs []uint64) ([]*VoucherOrder, error)
}

type SeckillVoucherRepository interface {
	GetSeckillVoucherByID(ctx context.Context, voucherID uint64) (*seckillvoucher.SeckillVoucher, error)
	DeductStock(ctx context.Context, voucherID uint64) (bool, error)
	DeductStockBatch(ctx context.Context, voucherID uint64, count int) (bool, error)
}

var SeckillLuaScript = redis.NewScript(`
local activityKey = KEYS[1]
local orderKey = KEYS[2]
local streamKey = KEYS[3]

local voucherId = ARGV[1]
local userId = ARGV[2]
local orderId = ARGV[3]

if redis.call('TYPE', activityKey).ok ~= 'hash' then
    return 3
end

local data = redis.call('HMGET', activityKey,
    'state', 'begin_ms', 'end_ms', 'stock',
    'init_token', 'initial_stock')

local beginMs = tonumber(data[2])
local endMs = tonumber(data[3])
local stock = tonumber(data[4])
local initial = tonumber(data[6])

if data[1] ~= 'READY'
    or not data[5] or data[5] == ''
    or not beginMs or not endMs or endMs <= beginMs
    or not initial or initial <= 0
    or not stock or stock < 0 or stock > initial
    or stock ~= math.floor(stock) then
    return 3
end

local t = redis.call('TIME')
local nowMs = tonumber(t[1]) * 1000
    + math.floor(tonumber(t[2]) / 1000)

if nowMs < beginMs then
    return 4
end

if nowMs >= endMs then
    return 5
end

-- 在任何写入前检查类型，避免可预见的 WRONGTYPE 部分写入。
local orderType = redis.call('TYPE', orderKey).ok
local streamType = redis.call('TYPE', streamKey).ok

if orderType ~= 'none' and orderType ~= 'set' then
    return 6
end

if streamType ~= 'none' and streamType ~= 'stream' then
    return 6
end

if redis.call('SISMEMBER', orderKey, userId) == 1 then
    return 2
end

if stock <= 0 then
    return 1
end

-- 1. 优先执行内存开销最大的 XADD，若因 OOM 失败直接返回，零回滚
local msgId = redis.pcall('XADD', streamKey, '*',
    'user_id', userId,
    'voucher_id', voucherId,
    'order_id', orderId)
if type(msgId) == 'table' and msgId.err then
    return 7
end

-- 2. 记录已抢用户，失败则利用刚生成的 msgId 清理 Stream 消息
local resSadd = redis.pcall('SADD', orderKey, userId)
if type(resSadd) == 'table' and resSadd.err then
    local delOk = redis.pcall('XDEL', streamKey, msgId)
    if type(delOk) == 'table' and delOk.err then
        return 8
    end
    return 7
end

-- 3. 原地扣减库存（不额外申请内存，基本不会失败）
local resDecr = redis.pcall('HINCRBY', activityKey, 'stock', -1)
if type(resDecr) == 'table' and resDecr.err then
    local remOk = redis.pcall('SREM', orderKey, userId)
    local delOk = redis.pcall('XDEL', streamKey, msgId)
    if (type(remOk) == 'table' and remOk.err) or (type(delOk) == 'table' and delOk.err) then
        return 8
    end
    return 7
end

return 0
`)

var unlockScript = redis.NewScript(`
local key = KEYS[1]
local token = ARGV[1]

if redis.call("GET", key) == token then
	return redis.call("DEL", key)
else
	return 0
end
`)

type Service struct {
	rdb               redis.Cmdable
	repo              VoucherOrderRepository
	seckillRepo       SeckillVoucherRepository
	idWorker          *idgen.RedisIDWorker
	txManager         tx.Manager
	consumerBatchSize int

	mu      sync.Mutex
	workers sync.WaitGroup
	cancel  context.CancelFunc
}

type ServiceOption func(*Service)

// WithConsumerBatchSize 配置新消息消费者的单次最大读取与组批条数，1 表示关闭批量退回单笔路径。
func WithConsumerBatchSize(size int) ServiceOption {
	return func(s *Service) {
		if size < 1 {
			size = 1
		}
		s.consumerBatchSize = size
	}
}

func NewService(repo VoucherOrderRepository, seckillRepo SeckillVoucherRepository, rdb redis.Cmdable, idWorker *idgen.RedisIDWorker, txManager tx.Manager, opts ...ServiceOption) *Service {
	svc := &Service{
		repo:              repo,
		seckillRepo:       seckillRepo,
		rdb:               rdb,
		idWorker:          idWorker,
		txManager:         txManager,
		consumerBatchSize: DefaultConsumerBatchSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

func (s *Service) newMessageBatchSize() int {
	if s.consumerBatchSize < 1 {
		return 1
	}
	return s.consumerBatchSize
}

// Start 创建消费者组并启动订单消费。
func (s *Service) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return nil
	}

	setupCtx, cancelSetup := context.WithTimeout(context.Background(), orderRedisTimeout)
	defer cancelSetup()
	if err := s.rdb.XGroupCreateMkStream(setupCtx, StreamOrderKey, StreamGroupName, "0").Err(); err != nil && !redis.HasErrorPrefix(err, "BUSYGROUP") {
		return fmt.Errorf("创建订单消费者组: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	instanceID := uuid.NewString()
	s.workers.Go(func() { s.consumeNewMessages(ctx, "order-new-"+instanceID) })
	s.workers.Go(func() { s.consumePendingMessages(ctx, "order-recover-"+instanceID) })
	return nil
}

func (s *Service) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return
	}
	s.cancel()
	s.workers.Wait()
	s.cancel = nil
}

// SeckillVoucher 处理秒杀优惠券请求，接受优惠券ID和用户ID作为参数，调用Lua脚本进行秒杀逻辑，并返回订单ID或错误
func (s *Service) SeckillVoucher(
	ctx context.Context,
	voucherID uint64,
	userID uint64,
) (int64, error) {
	if voucherID == 0 || userID == 0 {
		return 0, &errmsg.ErrInvalidParam
	}

	orderID, err := s.idWorker.NextID(ctx, "order")
	if err != nil {
		return 0, errmsg.NewError(errmsg.ErrInternalSec, err)
	}

	voucherText := strconv.FormatUint(voucherID, 10)

	keys := []string{
		seckillvoucher.ActivityKey(voucherID),
		"seckill:order:" + voucherText,
		StreamOrderKey,
	}

	result, err := SeckillLuaScript.Run(
		ctx, s.rdb, keys, voucherID, userID, orderID,
	).Int()
	if err != nil {
		return 0, errmsg.NewError(errmsg.ErrInternalSec, err)
	}

	switch result {
	case SeckillSuccess:
		return orderID, nil
	case SeckillNoStock:
		return 0, &errmsg.ErrNoStock
	case SeckillRepeatedOrder:
		return 0, &errmsg.ErrRepeatedOrder
	case SeckillNotReady:
		return 0, &errmsg.ErrSeckillNotReady
	case SeckillNotStarted:
		return 0, &errmsg.ErrSeckillNotStarted
	case SeckillEnded:
		return 0, &errmsg.ErrSeckillEnded
	case SeckillDataError:
		return 0, &errmsg.ErrInternalSec
	case SeckillRedisError:
		return 0, &errmsg.ErrInternalSec
	case SeckillUnexpectedError:
		// TODO: BLOCKED
		return 0, &errmsg.ErrInternalSec
	default:
		return 0, &errmsg.ErrInternalSec
	}
}

var (
	errOrderBusy         = errors.New("订单正在处理")
	errOrderStateUnknown = errors.New("订单落库状态待确认")
	errOrderIDCollision  = errors.New("订单 ID 与已存在订单的用户或优惠券不一致")
	errOrderConflict     = errors.New("用户已拥有该券的另一笔订单")
)

// CreateVoucherOrder 在同一事务中插入订单并扣减库存。
func (s *Service) CreateVoucherOrder(ctx context.Context, order *VoucherOrder) error {
	readyToCommit := false
	err := s.txManager.Transaction(ctx, func(ctx context.Context) error {
		if err := s.repo.CreateVoucherOrder(ctx, order); err != nil {
			return err
		}
		ok, err := s.seckillRepo.DeductStock(ctx, order.VoucherID)
		if err != nil {
			return err
		}
		if !ok {
			return &errmsg.ErrNoStock
		}
		readyToCommit = true
		return nil
	})
	if err != nil && readyToCommit {
		return fmt.Errorf("%w: %w", errOrderStateUnknown, err)
	}
	return err
}

// CreateVoucherOrdersBatch 在同一事务中批量插入同券订单并一次性扣减对应库存。
func (s *Service) CreateVoucherOrdersBatch(ctx context.Context, orders []*VoucherOrder) error {
	if len(orders) == 0 {
		return nil
	}
	voucherID := orders[0].VoucherID
	for _, order := range orders[1:] {
		if order.VoucherID != voucherID {
			return &errmsg.ErrInvalidParam
		}
	}

	readyToCommit := false
	err := s.txManager.Transaction(ctx, func(ctx context.Context) error {
		if err := s.repo.CreateVoucherOrders(ctx, orders); err != nil {
			return err
		}
		ok, err := s.seckillRepo.DeductStockBatch(ctx, voucherID, len(orders))
		if err != nil {
			return err
		}
		if !ok {
			return &errmsg.ErrNoStock
		}
		readyToCommit = true
		return nil
	})
	if err != nil && readyToCommit {
		return fmt.Errorf("%w: %w", errOrderStateUnknown, err)
	}
	return err
}

// GetVoucherOrderByID 根据订单 ID 查询优惠券订单。
func (s *Service) GetVoucherOrderByID(ctx context.Context, orderID uint64) (*VoucherOrder, error) {
	order, err := s.repo.GetVoucherOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, &errmsg.ErrOrderNotFound
	}
	return order, nil
}

// HandleVoucherOrder 落库并确认重投订单的身份。
func (s *Service) HandleVoucherOrder(ctx context.Context, order *VoucherOrder) error {
	lockKey := LockOrderKey + strconv.FormatUint(order.UserID, 10)
	token := uuid.NewString()
	lockCtx, cancelLock := context.WithTimeout(ctx, orderRedisTimeout)
	locked, err := s.rdb.SetNX(lockCtx, lockKey, token, orderLockTTL).Result()
	cancelLock()
	if err != nil {
		return err
	}
	if !locked {
		lookupCtx, cancel := context.WithTimeout(ctx, orderLookupTimeout)
		defer cancel()
		committed, err := s.orderCommitted(lookupCtx, order)
		if committed || errors.Is(err, errOrderIDCollision) {
			return err
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errOrderBusy, err)
		}
		return errOrderBusy
	}
	defer func() {
		// 事务超时或服务停机后仍尝试释放锁，Redis 不可用时由 TTL 兜底。
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderRedisTimeout)
		defer cancel()
		if err := unlockScript.Run(unlockCtx, s.rdb, []string{lockKey}, token).Err(); err != nil {
			log.Printf("[voucherorder] 释放订单 %d 的锁失败: %v", order.ID, err)
		}
	}()

	txCtx, cancelTx := context.WithTimeout(ctx, orderTxTimeout)
	err = s.CreateVoucherOrder(txCtx, order)
	cancelTx()
	if err == nil {
		return nil
	}
	duplicate := isDuplicateKeyError(err)
	if !duplicate && !errors.Is(err, errOrderStateUnknown) {
		return err
	}

	// 在事务外查主库，使用新的时限确认提交结果或唯一键冲突。
	lookupCtx, cancelLookup := context.WithTimeout(ctx, orderLookupTimeout)
	defer cancelLookup()
	committed, lookupErr := s.orderCommitted(lookupCtx, order)
	if committed || errors.Is(lookupErr, errOrderIDCollision) {
		return lookupErr
	}
	if lookupErr != nil {
		return fmt.Errorf("%w: %w", errOrderStateUnknown, lookupErr)
	}
	if errors.Is(err, errOrderStateUnknown) {
		return err
	}
	count, lookupErr := s.repo.CountByUserAndVoucher(lookupCtx, order.UserID, order.VoucherID)
	if lookupErr != nil {
		return fmt.Errorf("%w: %w", errOrderStateUnknown, lookupErr)
	}
	if count > 0 {
		return errOrderConflict
	}
	return fmt.Errorf("%w: %w", errOrderStateUnknown, err)
}

// orderCommitted 检查已经提交的订单，订单 ID 相同但归属不同属于数据冲突。
func (s *Service) orderCommitted(ctx context.Context, order *VoucherOrder) (bool, error) {
	existing, err := s.repo.GetVoucherOrderByID(ctx, order.ID)
	if err != nil || existing == nil {
		return false, err
	}
	if existing.UserID != order.UserID || existing.VoucherID != order.VoucherID {
		return false, errOrderIDCollision
	}
	return true, nil
}

// verifyCommittedOrders 使用独立超时从主库核对一批订单是否已落库且身份完全匹配。
func (s *Service) verifyCommittedOrders(ctx context.Context, orders []*VoucherOrder) (map[uint64]bool, error) {
	ids := make([]uint64, len(orders))
	for i, order := range orders {
		ids[i] = order.ID
	}

	lookupCtx, cancel := context.WithTimeout(ctx, orderLookupTimeout)
	defer cancel()

	existingList, err := s.repo.GetVoucherOrdersByIDs(lookupCtx, ids)
	if err != nil {
		return nil, err
	}

	existingByID := make(map[uint64]*VoucherOrder, len(existingList))
	for _, existing := range existingList {
		if existing != nil {
			existingByID[existing.ID] = existing
		}
	}

	confirmed := make(map[uint64]bool, len(existingByID))
	for _, order := range orders {
		existing := existingByID[order.ID]
		if existing != nil && existing.UserID == order.UserID && existing.VoucherID == order.VoucherID {
			confirmed[order.ID] = true
		}
	}
	return confirmed, nil
}

func isDuplicateKeyError(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// ParseMessage 解析Redis Stream消息，将消息内容转换为VoucherOrder对象，便于后续处理
func ParseMessage(values map[string]interface{}) *VoucherOrder {
	if values == nil {
		return nil
	}
	vid, vidErr := strconv.ParseUint(strVal(values["voucher_id"]), 10, 64)
	uid, uidErr := strconv.ParseUint(strVal(values["user_id"]), 10, 64)
	oid, oidErr := strconv.ParseUint(strVal(values["order_id"]), 10, 64)

	if vidErr != nil || uidErr != nil || oidErr != nil || vid == 0 || uid == 0 || oid == 0 {
		return nil
	}
	return &VoucherOrder{
		ID:        oid,
		UserID:    uid,
		VoucherID: vid,
	}
}

// strVal 将interface{}类型的值转换为字符串，如果值为nil则返回空字符串
func strVal(v interface{}) string {
	if v == nil {
		return ""
	}
	vstr, ok := v.(string)
	if !ok {
		return ""
	}
	return vstr
}
