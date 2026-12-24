package gptrecharge

import (
	"testing"

	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	"github.com/dujiao-next/internal/shared/jsonmap"

	"github.com/stretchr/testify/require"
)

// TestOrderSKUCodeResolvesChildItems 专用下单只把订单项挂在子单上，父单没有订单项。
// 只读展示若只读父单订单项，套餐编码会静默变成空串（详情页看不到所购套餐），
// 因此这里锁死三层口径：父单项优先、退到子单项、都没有时返回空串。
func TestOrderSKUCodeResolvesChildItems(t *testing.T) {
	item := func(code string) orderdomain.OrderItem {
		return orderdomain.OrderItem{SKUSnapshotJSON: jsonmap.JSON{"sku_code": code}}
	}

	t.Run("parent_items_first", func(t *testing.T) {
		order := &orderdomain.Order{
			Items: []orderdomain.OrderItem{item("PARENT")},
			Children: []orderdomain.Order{
				{Items: []orderdomain.OrderItem{item("CHILD")}},
			},
		}
		require.Equal(t, "PARENT", orderSKUCode(order))
	})

	t.Run("falls_back_to_first_child_with_items", func(t *testing.T) {
		order := &orderdomain.Order{
			Children: []orderdomain.Order{
				{},
				{Items: []orderdomain.OrderItem{item("CHILD-1")}},
			},
		}
		require.Equal(t, "CHILD-1", orderSKUCode(order))
	})

	t.Run("no_items_anywhere", func(t *testing.T) {
		require.Equal(t, "", orderSKUCode(&orderdomain.Order{Children: []orderdomain.Order{{}}}))
		require.Equal(t, "", orderSKUCode(nil))
	})

	t.Run("only_canonical_sku_code_key_counts", func(t *testing.T) {
		// 下单快照写入键唯一口径为 sku_code；其他猜测键不得再被当成命中来源。
		order := &orderdomain.Order{Items: []orderdomain.OrderItem{
			{SKUSnapshotJSON: jsonmap.JSON{"code": "WRONG"}},
			{SKUSnapshotJSON: jsonmap.JSON{"SKUCode": "WRONG"}},
		}}
		require.Equal(t, "", orderSKUCode(order))
	})

	t.Run("blank_code_skipped", func(t *testing.T) {
		order := &orderdomain.Order{Items: []orderdomain.OrderItem{
			{SKUSnapshotJSON: jsonmap.JSON{"sku_code": "   "}},
			{SKUSnapshotJSON: jsonmap.JSON{"sku_code": "PLUS"}},
		}}
		require.Equal(t, "PLUS", orderSKUCode(order))
	})
}
