package gpthttp

import (
	"errors"
	"strconv"
	"strings"

	gptcontract "github.com/dujiao-next/internal/modules/gptrecharge/contract"
	"github.com/dujiao-next/internal/platform/http/ginutil"
	"github.com/dujiao-next/internal/platform/http/response"

	"github.com/gin-gonic/gin"
)

// InventoryResponse 是内部卡库存只读汇总的响应体：只有 SKU 标识与各状态计数，
// 没有码体、指纹、批次号；供运营在专用页面确认四档可发量，不给任何导出路径。
type InventoryResponse struct {
	ProductID uint                               `json:"product_id"`
	Rows      []gptcontract.RechargeInventoryRow `json:"rows"`
	Totals    InventoryTotals                    `json:"totals"`
}

// InventoryTotals 是各状态合计，便于一次性判断是否需要补卡。
type InventoryTotals struct {
	Available   int64 `json:"available"`
	Reserved    int64 `json:"reserved"`
	Used        int64 `json:"used"`
	Quarantined int64 `json:"quarantined"`
}

// InventoryHandler 只读汇总内部卡库存；与订单后台处理器分开装配，
// 未装配该口时不注册入口（不改变既有后台处理器签名）。
type InventoryHandler struct {
	reader gptcontract.InventoryReader
}

// NewInventoryHandler 构造库存汇总处理器；reader 为 nil 时入口按停卖拒绝。
func NewInventoryHandler(reader gptcontract.InventoryReader) *InventoryHandler {
	return &InventoryHandler{reader: reader}
}

// RechargeInventory 处理 GET /admin/gpt-recharge/inventory?product_id=。
// 商品缺失或非充值用途统一 400（不区分"不存在"与"不是充值商品"，避免探测）。
func (h *InventoryHandler) RechargeInventory(c *gin.Context) {
	if h == nil || h.reader == nil {
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_disabled", nil)
		return
	}
	productID, err := strconv.ParseUint(strings.TrimSpace(c.Query("product_id")), 10, 64)
	if err != nil || productID == 0 {
		ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
		return
	}
	rows, err := h.reader.RechargeInventory(uint(productID))
	if err != nil {
		if errors.Is(err, gptcontract.ErrInventoryProductInvalid) {
			ginutil.RespondError(c, response.CodeBadRequest, "error.recharge_invalid_request", nil)
			return
		}
		ginutil.RespondError(c, response.CodeInternal, "error.recharge_inventory_failed", err)
		return
	}
	body := InventoryResponse{ProductID: uint(productID), Rows: rows}
	if body.Rows == nil {
		body.Rows = []gptcontract.RechargeInventoryRow{}
	}
	for _, row := range body.Rows {
		body.Totals.Available += row.Available
		body.Totals.Reserved += row.Reserved
		body.Totals.Used += row.Used
		body.Totals.Quarantined += row.Quarantined
	}
	response.Success(c, body)
}
