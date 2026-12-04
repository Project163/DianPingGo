package voucherorder

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"dianping/internal/module/seckillvoucher"
	"dianping/internal/tx"
	"dianping/pkg/errmsg"
	"dianping/pkg/idgen"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Mock repositories and dependencies
// =============================================================================

type mockVoucherOrderRepo struct {
	createVoucherOrderFunc    func(ctx context.Context, order *VoucherOrder) error
	countByUserAndVoucherFunc func(ctx context.Context, userID uint64, voucherID uint64) (int64, error)
	getVoucherOrderByIDFunc   func(ctx context.Context, orderID uint64) (*VoucherOrder, error)
}

func (m *mockVoucherOrderRepo) CreateVoucherOrder(ctx context.Context, order *VoucherOrder) error {
	if m.createVoucherOrderFunc != nil {
		return m.createVoucherOrderFunc(ctx, order)
	}
	return nil
}

func (m *mockVoucherOrderRepo) CountByUserAndVoucher(ctx context.Context, userID uint64, voucherID uint64) (int64, error) {
	if m.countByUserAndVoucherFunc != nil {
		return m.countByUserAndVoucherFunc(ctx, userID, voucherID)
	}
	return 0, nil
}

func (m *mockVoucherOrderRepo) GetVoucherOrderByID(ctx context.Context, orderID uint64) (*VoucherOrder, error) {
	if m.getVoucherOrderByIDFunc != nil {
		return m.getVoucherOrderByIDFunc(ctx, orderID)
	}
	return nil, nil
}

type mockSeckillVoucherRepo struct {
	getSeckillVoucherByIDFunc func(ctx context.Context, voucherID uint64) (*seckillvoucher.SeckillVoucher, error)
	deductStockFunc           func(ctx context.Context, voucherID uint64) (bool, error)
}

func (m *mockSeckillVoucherRepo) GetSeckillVoucherByID(ctx context.Context, voucherID uint64) (*seckillvoucher.SeckillVoucher, error) {
	if m.getSeckillVoucherByIDFunc != nil {
		return m.getSeckillVoucherByIDFunc(ctx, voucherID)
	}
	return nil, nil
}

func (m *mockSeckillVoucherRepo) DeductStock(ctx context.Context, voucherID uint64) (bool, error) {
	if m.deductStockFunc != nil {
		return m.deductStockFunc(ctx, voucherID)
	}
	return true, nil
}

type mockTxManager struct {
	transactionFunc func(ctx context.Context, fn func(ctx context.Context) error) error
}

func (m *mockTxManager) Transaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if m.transactionFunc != nil {
		return m.transactionFunc(ctx, fn)
	}
	return fn(ctx)
}

// =============================================================================
// Setup
// =============================================================================

func setUpVoucherOrderService(t *testing.T) (*Service, *mockVoucherOrderRepo, *mockSeckillVoucherRepo, *mockTxManager, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{
		Addr: mr.Addr(),
	})
	t.Cleanup(func() {
		require.NoError(t, rdb.Close())
	})

	orderRepo := new(mockVoucherOrderRepo)
	seckillRepo := new(mockSeckillVoucherRepo)
	txMgr := new(mockTxManager)
	idWorker := idgen.NewRedisIDWorker(rdb)

	svc := NewService(orderRepo, seckillRepo, rdb, idWorker, txMgr)
	return svc, orderRepo, seckillRepo, txMgr, mr
}

func setUpReadySeckillActivity(mr *miniredis.Miniredis, voucherID uint64, stock int) string {
	now := time.Unix(1_800_000_000, 0)
	mr.SetTime(now)
	key := seckillvoucher.ActivityKey(voucherID)
	mr.HSet(key,
		"state", "READY",
		"begin_ms", strconv.FormatInt(now.Add(-time.Minute).UnixMilli(), 10),
		"end_ms", strconv.FormatInt(now.Add(time.Minute).UnixMilli(), 10),
		"stock", strconv.Itoa(stock),
		"initial_stock", strconv.Itoa(max(1, stock)),
		"init_token", "test-init-token",
	)
	return key
}

// =============================================================================
// SeckillVoucher
// =============================================================================

func TestService_SeckillVoucher(t *testing.T) {
	t.Run("seckill successfully", func(t *testing.T) {
		svc, _, _, _, mr := setUpVoucherOrderService(t)
		ctx := context.Background()

		activityKey := setUpReadySeckillActivity(mr, 100, 10)

		orderID, err := svc.SeckillVoucher(ctx, 100, 1)
		require.NoError(t, err)
		require.NotZero(t, orderID)

		require.Equal(t, "9", mr.HGet(activityKey, "stock"))
		isMember, err := mr.SIsMember("seckill:order:100", "1")
		require.NoError(t, err)
		require.True(t, isMember)
	})

	t.Run("seckill with no stock returns ErrNoStock", func(t *testing.T) {
		svc, _, _, _, mr := setUpVoucherOrderService(t)
		ctx := context.Background()

		setUpReadySeckillActivity(mr, 100, 0)

		orderID, err := svc.SeckillVoucher(ctx, 100, 1)
		require.Error(t, err)
		require.Equal(t, int64(0), orderID)
		require.Equal(t, &errmsg.ErrNoStock, err)
	})

	t.Run("missing activity returns ErrSeckillNotReady", func(t *testing.T) {
		svc, _, _, _, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		orderID, err := svc.SeckillVoucher(ctx, 100, 1)
		require.ErrorIs(t, err, &errmsg.ErrSeckillNotReady)
		require.Zero(t, orderID)
	})

	t.Run("repeated order returns ErrRepeatedOrder", func(t *testing.T) {
		svc, _, _, _, mr := setUpVoucherOrderService(t)
		ctx := context.Background()

		activityKey := setUpReadySeckillActivity(mr, 100, 10)

		// First order succeeds
		firstID, err := svc.SeckillVoucher(ctx, 100, 1)
		require.NoError(t, err)
		require.NotZero(t, firstID)

		// Second order with same user and voucher should fail
		orderID, err := svc.SeckillVoucher(ctx, 100, 1)
		require.Error(t, err)
		require.Equal(t, int64(0), orderID)
		require.Equal(t, &errmsg.ErrRepeatedOrder, err)
		require.Equal(t, "9", mr.HGet(activityKey, "stock"))
		messages, err := svc.rdb.XLen(ctx, StreamOrderKey).Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, messages)
	})

	t.Run("different users can seckill same voucher", func(t *testing.T) {
		svc, _, _, _, mr := setUpVoucherOrderService(t)
		ctx := context.Background()

		activityKey := setUpReadySeckillActivity(mr, 100, 5)

		// User 1 orders
		id1, err := svc.SeckillVoucher(ctx, 100, 1)
		require.NoError(t, err)
		require.NotZero(t, id1)

		// User 2 orders
		id2, err := svc.SeckillVoucher(ctx, 100, 2)
		require.NoError(t, err)
		require.NotZero(t, id2)

		require.Equal(t, "3", mr.HGet(activityKey, "stock"))
	})
}

// =============================================================================
// CreateVoucherOrder
// =============================================================================

func TestService_CreateVoucherOrder(t *testing.T) {
	t.Run("create order successfully in transaction", func(t *testing.T) {
		svc, orderRepo, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		// Mock txManager to execute the transaction function directly
		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			return fn(ctx)
		}

		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			require.Equal(t, uint64(100), voucherID)
			return true, nil
		}

		orderRepo.createVoucherOrderFunc = func(ctx context.Context, order *VoucherOrder) error {
			require.Equal(t, uint64(100), order.VoucherID)
			require.Equal(t, uint64(1), order.UserID)
			return nil
		}

		order := &VoucherOrder{ID: 12345, UserID: 1, VoucherID: 100, PayType: 1, Status: 0}
		err := svc.CreateVoucherOrder(ctx, order)
		require.NoError(t, err)
	})

	t.Run("create order with stock deduction failure aborts the transaction", func(t *testing.T) {
		svc, _, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			err := fn(ctx)
			require.ErrorIs(t, err, &errmsg.ErrNoStock)
			return err
		}
		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			return false, nil
		}

		order := &VoucherOrder{ID: 1, UserID: 1, VoucherID: 100}
		require.ErrorIs(t, svc.CreateVoucherOrder(ctx, order), &errmsg.ErrNoStock)
	})

	t.Run("create order with DB error during deduction", func(t *testing.T) {
		svc, _, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			return fn(ctx)
		}

		dbErr := errors.New("database error")
		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			return false, dbErr
		}

		order := &VoucherOrder{ID: 1, UserID: 1, VoucherID: 100}
		err := svc.CreateVoucherOrder(ctx, order)
		require.Error(t, err)
		require.Equal(t, dbErr, err)
	})

	t.Run("create order with order insertion failure", func(t *testing.T) {
		svc, orderRepo, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			return fn(ctx)
		}

		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			return true, nil
		}

		orderRepo.createVoucherOrderFunc = func(ctx context.Context, order *VoucherOrder) error {
			return errors.New("insert failed")
		}

		order := &VoucherOrder{ID: 1, UserID: 1, VoucherID: 100}
		err := svc.CreateVoucherOrder(ctx, order)
		require.Error(t, err)
	})
}

// =============================================================================
// GetVoucherOrderByID
// =============================================================================

func TestService_GetVoucherOrderByID(t *testing.T) {
	t.Run("get order by ID successfully", func(t *testing.T) {
		svc, orderRepo, _, _, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		expected := &VoucherOrder{ID: 12345, UserID: 1, VoucherID: 100, PayType: 1, Status: 0}
		orderRepo.getVoucherOrderByIDFunc = func(ctx context.Context, orderID uint64) (*VoucherOrder, error) {
			require.Equal(t, uint64(12345), orderID)
			return expected, nil
		}

		order, err := svc.GetVoucherOrderByID(ctx, 12345)
		require.NoError(t, err)
		require.NotNil(t, order)
		require.Equal(t, expected.ID, order.ID)
		require.Equal(t, expected.UserID, order.UserID)
	})

	t.Run("order not found returns ErrOrderNotFound", func(t *testing.T) {
		svc, orderRepo, _, _, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		orderRepo.getVoucherOrderByIDFunc = func(ctx context.Context, orderID uint64) (*VoucherOrder, error) {
			return nil, nil
		}

		order, err := svc.GetVoucherOrderByID(ctx, 99999)
		require.Error(t, err)
		require.Nil(t, order)
		require.Equal(t, &errmsg.ErrOrderNotFound, err)
	})

	t.Run("repository DB error is propagated", func(t *testing.T) {
		svc, orderRepo, _, _, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		dbErr := errors.New("db connection lost")
		orderRepo.getVoucherOrderByIDFunc = func(ctx context.Context, orderID uint64) (*VoucherOrder, error) {
			return nil, dbErr
		}

		order, err := svc.GetVoucherOrderByID(ctx, 12345)
		require.ErrorIs(t, err, dbErr)
		require.Nil(t, order)
	})
}

// =============================================================================
// HandleVoucherOrder
// =============================================================================

func TestService_HandleVoucherOrder(t *testing.T) {
	t.Run("handle order successfully with distributed lock", func(t *testing.T) {
		svc, orderRepo, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			return fn(ctx)
		}

		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			return true, nil
		}

		orderRepo.createVoucherOrderFunc = func(ctx context.Context, order *VoucherOrder) error {
			return nil
		}

		order := &VoucherOrder{ID: 12345, UserID: 1, VoucherID: 100}
		err := svc.HandleVoucherOrder(ctx, order)
		require.NoError(t, err)
	})

	t.Run("different users can obtain independent locks", func(t *testing.T) {
		svc, orderRepo, seckillRepo, txMgr, _ := setUpVoucherOrderService(t)
		ctx := context.Background()

		txMgr.transactionFunc = func(ctx context.Context, fn func(ctx context.Context) error) error {
			return fn(ctx)
		}

		seckillRepo.deductStockFunc = func(ctx context.Context, voucherID uint64) (bool, error) {
			return true, nil
		}

		callCount := 0
		orderRepo.createVoucherOrderFunc = func(ctx context.Context, order *VoucherOrder) error {
			callCount++
			return nil
		}

		// User 1
		err := svc.HandleVoucherOrder(ctx, &VoucherOrder{ID: 1, UserID: 1, VoucherID: 100})
		require.NoError(t, err)

		// User 2 — should succeed with independent lock
		err = svc.HandleVoucherOrder(ctx, &VoucherOrder{ID: 2, UserID: 2, VoucherID: 100})
		require.NoError(t, err)

		require.Equal(t, 2, callCount)
	})
}

// =============================================================================
// Stream consumption
// =============================================================================

func TestService_PendingScanLeavesInFlightOrderAlone(t *testing.T) {
	svc, orderRepo, seckillRepo, txMgr, mr := setUpVoucherOrderService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mr.SetTime(time.Unix(1_800_000_000, 0))
	const consumer = "order-new-test"

	msg := deliverOrderMessage(t, ctx, svc.rdb, consumer, testOrderMessage())

	transactionStarted := make(chan struct{})
	allowCommit := make(chan struct{})
	var transactions, ordersWritten, stockDeductions atomic.Int32
	txMgr.transactionFunc = func(ctx context.Context, fn func(context.Context) error) error {
		if transactions.Add(1) == 1 {
			close(transactionStarted)
			select {
			case <-allowCommit:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return fn(ctx)
	}
	orderRepo.createVoucherOrderFunc = func(context.Context, *VoucherOrder) error {
		ordersWritten.Add(1)
		return nil
	}
	seckillRepo.deductStockFunc = func(context.Context, uint64) (bool, error) {
		stockDeductions.Add(1)
		return true, nil
	}

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		svc.processMessage(ctx, consumer, msg)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	select {
	case <-transactionStarted:
	case <-ctx.Done():
		t.Fatal("new-message handler did not reach its transaction")
	}

	// Scan once while the first delivery is still in flight, without waiting for a ticker.
	svc.processPendingList(ctx, "order-recover-test", "0-0")
	pending, err := svc.rdb.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: StreamOrderKey,
		Group:  StreamGroupName,
		Start:  msg.ID,
		End:    msg.ID,
		Count:  1,
	}).Result()
	require.NoError(t, err)
	if assert.Len(t, pending, 1, "the order must stay pending until its transaction completes") {
		assert.EqualValues(t, 1, pending[0].RetryCount, "the pending scan must not redeliver the in-flight order")
	}

	close(allowCommit)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("new-message handler did not finish after the transaction was released")
	}

	require.EqualValues(t, 1, ordersWritten.Load())
	require.EqualValues(t, 1, stockDeductions.Load())
	summary, err := svc.rdb.XPending(ctx, StreamOrderKey, StreamGroupName).Result()
	require.NoError(t, err)
	require.Zero(t, summary.Count, "the successful order must be acknowledged")
	deadLetters, err := svc.rdb.XRange(ctx, DeadStreamKey, "-", "+").Result()
	require.NoError(t, err)
	require.Empty(t, deadLetters, "the pending scan must not dead-letter an in-flight order")
}

func testOrderMessage() map[string]string {
	return map[string]string{"order_id": "12345", "user_id": "1", "voucher_id": "100"}
}

func deliverOrderMessage(t *testing.T, ctx context.Context, rdb redis.Cmdable, consumer string, values map[string]string) redis.XMessage {
	t.Helper()
	require.NoError(t, rdb.XGroupCreateMkStream(ctx, StreamOrderKey, StreamGroupName, "0").Err())
	id, err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: StreamOrderKey, Values: values}).Result()
	require.NoError(t, err)
	streams, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: StreamGroupName, Consumer: consumer, Streams: []string{StreamOrderKey, ">"}, Count: 1, Block: -1,
	}).Result()
	require.NoError(t, err)
	require.Len(t, streams, 1)
	require.Len(t, streams[0].Messages, 1)
	msg := streams[0].Messages[0]
	require.Equal(t, id, msg.ID)
	return msg
}

func assertOrderStreamState(t *testing.T, ctx context.Context, rdb redis.Cmdable, pendingCount, deadCount int64) {
	t.Helper()
	pending, err := rdb.XPending(ctx, StreamOrderKey, StreamGroupName).Result()
	require.NoError(t, err)
	require.Equal(t, pendingCount, pending.Count)
	dead, err := rdb.XLen(ctx, DeadStreamKey).Result()
	require.NoError(t, err)
	require.Equal(t, deadCount, dead)
}

func TestService_PendingRecovery(t *testing.T) {
	for _, committedBeforeRecovery := range []bool{false, true} {
		name := "abandoned order"
		if committedBeforeRecovery {
			name = "committed order without ACK"
		}
		t.Run(name, func(t *testing.T) {
			svc, repo, seckillRepo, _, mr := setUpVoucherOrderService(t)
			ctx := t.Context()
			now := time.Unix(1_800_000_000, 0)
			mr.SetTime(now)
			msg := deliverOrderMessage(t, ctx, svc.rdb, "c1", testOrderMessage())
			var saved *VoucherOrder
			stock := 1
			repo.createVoucherOrderFunc = func(_ context.Context, order *VoucherOrder) error {
				if saved != nil {
					return &mysql.MySQLError{Number: 1062}
				}
				saved = order
				return nil
			}
			repo.getVoucherOrderByIDFunc = func(context.Context, uint64) (*VoucherOrder, error) { return saved, nil }
			seckillRepo.deductStockFunc = func(context.Context, uint64) (bool, error) {
				require.Positive(t, stock, "a replay must not attempt another deduction")
				stock--
				return true, nil
			}
			if committedBeforeRecovery {
				require.NoError(t, svc.HandleVoucherOrder(ctx, ParseMessage(msg.Values)))
			}

			mr.SetTime(now.Add(pendingMinIdle - time.Millisecond))
			svc.processPendingList(ctx, "new-worker", "0-0")
			assertOrderStreamState(t, ctx, svc.rdb, 1, 0)
			mr.SetTime(now.Add(pendingMinIdle + time.Millisecond))
			svc.processPendingList(ctx, "new-worker", "0-0")
			assertOrderStreamState(t, ctx, svc.rdb, 0, 0)
			require.Equal(t, ParseMessage(msg.Values), saved)
			require.Zero(t, stock)
		})
	}
}

func TestService_OrderBusyStaysPending(t *testing.T) {
	svc, repo, _, txMgr, _ := setUpVoucherOrderService(t)
	ctx := t.Context()
	const consumer = "order-worker"
	msg := deliverOrderMessage(t, ctx, svc.rdb, consumer, testOrderMessage())
	require.NoError(t, svc.rdb.Set(ctx, LockOrderKey+"1", "another-attempt", orderLockTTL).Err())
	txMgr.transactionFunc = func(context.Context, func(context.Context) error) error {
		t.Fatal("a busy order must not start a transaction")
		return nil
	}
	for i := 0; i <= MaxRetries; i++ {
		svc.processMessage(ctx, consumer, msg)
	}
	assertOrderStreamState(t, ctx, svc.rdb, 1, 0)
	require.ErrorIs(t, svc.rdb.HGet(ctx, RetryKey, msg.ID).Err(), redis.Nil)

	repo.getVoucherOrderByIDFunc = func(context.Context, uint64) (*VoucherOrder, error) {
		return ParseMessage(msg.Values), nil
	}
	svc.processMessage(ctx, consumer, msg)
	assertOrderStreamState(t, ctx, svc.rdb, 0, 0)
}

func TestService_UnknownCommitStaysPendingUntilConfirmed(t *testing.T) {
	svc, repo, _, txMgr, _ := setUpVoucherOrderService(t)
	ctx := t.Context()
	const consumer = "order-worker"
	msg := deliverOrderMessage(t, ctx, svc.rdb, consumer, testOrderMessage())
	txMgr.transactionFunc = func(ctx context.Context, fn func(context.Context) error) error {
		if err := fn(ctx); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	svc.processMessage(ctx, consumer, msg)
	assertOrderStreamState(t, ctx, svc.rdb, 1, 0)
	require.ErrorIs(t, svc.rdb.HGet(ctx, RetryKey, msg.ID).Err(), redis.Nil)

	repo.getVoucherOrderByIDFunc = func(context.Context, uint64) (*VoucherOrder, error) {
		return ParseMessage(msg.Values), nil
	}
	svc.processMessage(ctx, consumer, msg)
	assertOrderStreamState(t, ctx, svc.rdb, 0, 0)
}

func TestService_DLQRequiresCurrentOwnerAndSuccessfulAppend(t *testing.T) {
	svc, _, _, _, mr := setUpVoucherOrderService(t)
	ctx := t.Context()
	now := time.Unix(1_800_000_000, 0)
	mr.SetTime(now)
	msg := deliverOrderMessage(t, ctx, svc.rdb, "old-worker", map[string]string{"order_id": "invalid", "extra": "original"})
	require.NoError(t, svc.rdb.HSet(ctx, RetryKey, msg.ID, 2).Err())
	mr.SetTime(now.Add(pendingMinIdle + time.Second))
	claimed, _, err := svc.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: StreamOrderKey, Group: StreamGroupName, Consumer: "new-worker", Start: "0-0", MinIdle: pendingMinIdle, Count: 1,
	}).Result()
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	svc.processMessage(ctx, "old-worker", msg)
	assertOrderStreamState(t, ctx, svc.rdb, 1, 0)
	require.NoError(t, svc.rdb.Set(ctx, DeadStreamKey, "wrong type", 0).Err())
	svc.processMessage(ctx, "new-worker", msg)
	pending, err := svc.rdb.XPending(ctx, StreamOrderKey, StreamGroupName).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, pending.Count)
	count, err := svc.rdb.HGet(ctx, RetryKey, msg.ID).Result()
	require.NoError(t, err)
	require.Equal(t, "2", count)

	require.NoError(t, svc.rdb.Del(ctx, DeadStreamKey).Err())
	svc.processMessage(ctx, "new-worker", msg)
	svc.processMessage(ctx, "new-worker", msg)
	assertOrderStreamState(t, ctx, svc.rdb, 0, 1)
	require.ErrorIs(t, svc.rdb.HGet(ctx, RetryKey, msg.ID).Err(), redis.Nil)
	dead, err := svc.rdb.XRange(ctx, DeadStreamKey, "-", "+").Result()
	require.NoError(t, err)
	require.Equal(t, msg.ID, dead[0].Values["original_id"])
	require.JSONEq(t, `{"order_id":"invalid","extra":"original"}`, strVal(dead[0].Values["payload"]))
}

// =============================================================================
// ParseMessage
// =============================================================================

func TestParseMessage(t *testing.T) {
	t.Run("parse valid message", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id":    "1",
			"voucher_id": "100",
			"order_id":   "12345",
		}
		order := ParseMessage(values)
		require.NotNil(t, order)
		require.Equal(t, uint64(12345), order.ID)
		require.Equal(t, uint64(1), order.UserID)
		require.Equal(t, uint64(100), order.VoucherID)
	})

	t.Run("parse nil values returns nil", func(t *testing.T) {
		order := ParseMessage(nil)
		require.Nil(t, order)
	})

	t.Run("parse missing user_id returns nil", func(t *testing.T) {
		values := map[string]interface{}{
			"voucher_id": "100",
			"order_id":   "12345",
		}
		order := ParseMessage(values)
		require.Nil(t, order)
	})

	t.Run("parse missing voucher_id returns nil", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id":  "1",
			"order_id": "12345",
		}
		order := ParseMessage(values)
		require.Nil(t, order)
	})

	t.Run("parse missing order_id returns nil", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id":    "1",
			"voucher_id": "100",
		}
		order := ParseMessage(values)
		require.Nil(t, order)
	})

	t.Run("parse zero values returns nil", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id":    "0",
			"voucher_id": "100",
			"order_id":   "12345",
		}
		order := ParseMessage(values)
		require.Nil(t, order)
	})

	t.Run("parse overflowing order ID returns nil", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id": "1", "voucher_id": "100", "order_id": "18446744073709551616",
		}
		require.Nil(t, ParseMessage(values))
	})

	t.Run("parse non-string values", func(t *testing.T) {
		values := map[string]interface{}{
			"user_id":    1,
			"voucher_id": 100,
			"order_id":   12345,
		}
		// Non-string values convert to empty strings via strVal
		order := ParseMessage(values)
		require.Nil(t, order)
	})
}

// Ensure mocks satisfy interfaces
var _ VoucherOrderRepository = (*mockVoucherOrderRepo)(nil)
var _ SeckillVoucherRepository = (*mockSeckillVoucherRepo)(nil)
var _ tx.Manager = (*mockTxManager)(nil)

// Ensure idgen is importable
var _ = idgen.NewRedisIDWorker
