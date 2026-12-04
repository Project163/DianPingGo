//go:build integration

package voucherorder

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"dianping/internal/module/seckillvoucher"
	"dianping/internal/tx"
	"dianping/pkg/errmsg"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func setUpVoucherOrderDB(t *testing.T) *gorm.DB {
	t.Helper()

	ctx := context.Background()

	ctr, err := tcmysql.Run(ctx,
		"mysql:5.7",
		tcmysql.WithDatabase("dianping_test"),
		tcmysql.WithUsername("test"),
		tcmysql.WithPassword("test"),
		tcmysql.WithScripts(filepath.Join("testdata", "schema.sql")),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, tc.TerminateContainer(ctr))
	})

	dsn, err := ctr.ConnectionString(ctx, "parseTime=true", "loc=Local", "charset=utf8mb4")
	require.NoError(t, err)
	db, err := gorm.Open(gormmysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return db
}

func setUpVoucherOrderRepo(t *testing.T) (*Repository, *gorm.DB) {
	t.Helper()
	db := setUpVoucherOrderDB(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() {
		require.NoError(t, tx.Rollback().Error)
	})

	return NewRepository(tx), tx
}

func TestRepository_CreateVoucherOrder(t *testing.T) {
	t.Run("create order successfully", func(t *testing.T) {
		repo, db := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		order := &VoucherOrder{
			ID:        12345,
			UserID:    1,
			VoucherID: 100,
			PayType:   1,
			Status:    0,
		}
		err := repo.CreateVoucherOrder(ctx, order)
		require.NoError(t, err)

		// Verify order was inserted
		var got VoucherOrder
		err = db.WithContext(ctx).Where("id = ?", 12345).First(&got).Error
		require.NoError(t, err)
		require.Equal(t, order.ID, got.ID)
		require.Equal(t, order.UserID, got.UserID)
		require.Equal(t, order.VoucherID, got.VoucherID)
		require.Equal(t, order.PayType, got.PayType)
		require.Equal(t, order.Status, got.Status)
	})

	t.Run("duplicate order ID returns error", func(t *testing.T) {
		repo, _ := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		order1 := &VoucherOrder{ID: 10001, UserID: 1, VoucherID: 100, PayType: 1, Status: 0}
		err := repo.CreateVoucherOrder(ctx, order1)
		require.NoError(t, err)

		// Duplicate primary key
		order2 := &VoucherOrder{ID: 10001, UserID: 2, VoucherID: 200, PayType: 1, Status: 0}
		err = repo.CreateVoucherOrder(ctx, order2)
		require.Error(t, err)
	})
}

func TestRepository_CountByUserAndVoucher(t *testing.T) {
	t.Run("count returns correct number", func(t *testing.T) {
		repo, db := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		orders := []VoucherOrder{
			{ID: 1, UserID: 10, VoucherID: 50, PayType: 1, Status: 0},
			{ID: 4, UserID: 10, VoucherID: 99, PayType: 1, Status: 0},
			{ID: 5, UserID: 20, VoucherID: 50, PayType: 1, Status: 0},
		}
		err := db.WithContext(ctx).Create(&orders).Error
		require.NoError(t, err)

		// User 10, Voucher 50 -> 1 order
		count, err := repo.CountByUserAndVoucher(ctx, 10, 50)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)

		// User 10, Voucher 99 -> 1 order
		count, err = repo.CountByUserAndVoucher(ctx, 10, 99)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)

		// User 20, Voucher 50 -> 1 order
		count, err = repo.CountByUserAndVoucher(ctx, 20, 50)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)

		// User 999, Voucher 50 -> 0 orders
		count, err = repo.CountByUserAndVoucher(ctx, 999, 50)
		require.NoError(t, err)
		require.Equal(t, int64(0), count)
	})

	t.Run("count with no matching records returns zero", func(t *testing.T) {
		repo, _ := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		count, err := repo.CountByUserAndVoucher(ctx, 999, 999)
		require.NoError(t, err)
		require.Equal(t, int64(0), count)
	})
}

func TestRepository_GetVoucherOrderByID(t *testing.T) {
	t.Run("get order by ID successfully", func(t *testing.T) {
		repo, db := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		seed := &VoucherOrder{ID: 54321, UserID: 5, VoucherID: 200, PayType: 1, Status: 0}
		err := db.WithContext(ctx).Create(seed).Error
		require.NoError(t, err)

		got, err := repo.GetVoucherOrderByID(ctx, 54321)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, seed.ID, got.ID)
		require.Equal(t, seed.UserID, got.UserID)
		require.Equal(t, seed.VoucherID, got.VoucherID)
		require.Equal(t, seed.PayType, got.PayType)
	})

	t.Run("get order by non-existent ID returns nil", func(t *testing.T) {
		repo, _ := setUpVoucherOrderRepo(t)
		ctx := context.Background()

		got, err := repo.GetVoucherOrderByID(ctx, 999999)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

// synchronizedInsert holds both transactions immediately before the real insert.
type synchronizedInsert struct {
	VoucherOrderRepository
	arrived chan struct{}
	release chan struct{}
}

func (r *synchronizedInsert) CreateVoucherOrder(ctx context.Context, order *VoucherOrder) error {
	r.arrived <- struct{}{}
	select {
	case <-r.release:
		return r.VoucherOrderRepository.CreateVoucherOrder(ctx, order)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestMySQLVoucherOrderTransactions(t *testing.T) {
	db := setUpVoucherOrderDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	repo := NewRepository(db)
	svc := NewService(repo, seckillvoucher.NewRepository(db), rdb, nil, tx.NewGormManager(db))

	seedStock := func(voucherID, stock int) {
		t.Helper()
		require.NoError(t, db.WithContext(ctx).Exec(
			"INSERT INTO tb_seckill_voucher (voucher_id, stock, begin_time, end_time) VALUES (?, ?, NOW(), NOW())",
			voucherID, stock).Error)
	}
	assertState := func(voucherID, stock int, orderIDs ...uint64) {
		t.Helper()
		var actualStock int
		require.NoError(t, db.WithContext(ctx).Raw("SELECT stock FROM tb_seckill_voucher WHERE voucher_id = ?", voucherID).Scan(&actualStock).Error)
		require.Equal(t, stock, actualStock)
		var ids []uint64
		require.NoError(t, db.WithContext(ctx).Model(&VoucherOrder{}).Where("voucher_id = ?", voucherID).Order("id").Pluck("id", &ids).Error)
		require.ElementsMatch(t, orderIDs, ids)
	}

	t.Run("replay after stock exhaustion and conflicting order", func(t *testing.T) {
		seedStock(100, 1)
		order := &VoucherOrder{ID: 1001, UserID: 10, VoucherID: 100}
		require.NoError(t, svc.HandleVoucherOrder(ctx, order))
		require.NoError(t, svc.HandleVoucherOrder(ctx, order))
		require.ErrorIs(t, svc.HandleVoucherOrder(ctx, &VoucherOrder{ID: 1002, UserID: 10, VoucherID: 100}), errOrderConflict)
		require.ErrorIs(t, svc.HandleVoucherOrder(ctx, &VoucherOrder{ID: 1001, UserID: 11, VoucherID: 100}), errOrderIDCollision)
		assertState(100, 0, 1001)
	})

	t.Run("no stock rolls back insert", func(t *testing.T) {
		seedStock(200, 0)
		err := svc.HandleVoucherOrder(ctx, &VoucherOrder{ID: 2001, UserID: 20, VoucherID: 200})
		require.ErrorIs(t, err, &errmsg.ErrNoStock)
		assertState(200, 0)
	})

	t.Run("concurrent transactions and redelivery", func(t *testing.T) {
		seedStock(300, 2)
		barrier := &synchronizedInsert{VoucherOrderRepository: repo, arrived: make(chan struct{}, 2), release: make(chan struct{})}
		concurrentSvc := NewService(barrier, seckillvoucher.NewRepository(db), rdb, nil, tx.NewGormManager(db))
		orders := []*VoucherOrder{{ID: 3001, UserID: 30, VoucherID: 300}, {ID: 3002, UserID: 30, VoucherID: 300}}
		results := make(chan error, 2)
		for _, order := range orders {
			go func(order *VoucherOrder) { results <- concurrentSvc.CreateVoucherOrder(ctx, order) }(order)
		}
		for i := 0; i < 2; i++ {
			select {
			case <-barrier.arrived:
			case <-ctx.Done():
				close(barrier.release)
				t.Fatal(ctx.Err())
			}
		}
		close(barrier.release)
		first, second := <-results, <-results
		require.True(t, (first == nil) != (second == nil), "expected one committed transaction: %v, %v", first, second)
		var winner VoucherOrder
		require.NoError(t, db.WithContext(ctx).Where("user_id = ? AND voucher_id = ?", 30, 300).First(&winner).Error)
		loser := orders[0]
		if loser.ID == winner.ID {
			loser = orders[1]
		}
		require.NoError(t, svc.HandleVoucherOrder(ctx, &winner))
		require.ErrorIs(t, svc.HandleVoucherOrder(ctx, loser), errOrderConflict)
		assertState(300, 1, winner.ID)
	})
}
