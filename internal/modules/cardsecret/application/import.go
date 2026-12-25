package application

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	cardsecretrecharge "github.com/dujiao-next/internal/modules/cardsecret/application/recharge"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
)

// CreateCardSecretBatchInput 批量录入卡密输入
type CreateCardSecretBatchInput struct {
	ProductID   uint
	SKUID       uint
	Secrets     []string
	BatchNo     string
	Note        string
	Source      string
	AdminID     uint
	Deduplicate *bool
}

// CreateCardSecretBatch 批量录入卡密
func (s *Service) CreateCardSecretBatch(input CreateCardSecretBatchInput) (*cardsecretdomain.Batch, int, error) {
	if input.ProductID == 0 {
		return nil, 0, ErrInvalid
	}
	if len(input.Secrets) == 0 {
		return nil, 0, ErrInvalid
	}

	product, err := s.productRepo.GetByID(strings.TrimSpace(strconv.FormatUint(uint64(input.ProductID), 10)))
	if err != nil {
		return nil, 0, ErrProductFetchFailed
	}
	if product == nil {
		return nil, 0, ErrProductNotFound
	}
	sku, err := s.resolveCardSecretSKU(product.ID, input.SKUID)
	if err != nil {
		return nil, 0, err
	}

	normalized := normalizeSecrets(input.Secrets, shouldDeduplicateCardSecrets(input.Deduplicate))
	if len(normalized) == 0 {
		return nil, 0, ErrInvalid
	}
	if s.batchRepo == nil {
		return nil, 0, ErrBatchCreateFailed
	}

	isRecharge := strings.TrimSpace(product.FulfillmentType) == constants.FulfillmentTypeGPTRecharge
	if isRecharge {
		if s.rechargePolicy == nil {
			return nil, 0, ErrInvalid
		}
		for _, plain := range normalized {
			// 事务外只是快速失败：校验拒绝统一归一为 ErrInvalid（HTTP 400），与事务内
			// 重读校验同口径，避免把入参问题报成 500。
			if _, err := s.rechargePolicy.Validate(product.ID, *sku, plain); err != nil {
				return nil, 0, ErrInvalid
			}
		}
	} else {
		for _, plain := range normalized {
			if _, ok := cardsecretrecharge.ReservedPrefix(plain); ok {
				return nil, 0, ErrRechargeReservedPrefix
			}
		}
	}

	batchNo := strings.TrimSpace(input.BatchNo)
	if batchNo == "" {
		batchNo = generateBatchNo()
	}
	source := strings.TrimSpace(input.Source)
	if source == "" {
		source = constants.CardSecretSourceManual
	}

	now := time.Now()
	batch := &cardsecretdomain.Batch{
		ProductID:  input.ProductID,
		SKUID:      sku.ID,
		BatchNo:    batchNo,
		Source:     source,
		TotalCount: len(normalized),
		Note:       strings.TrimSpace(input.Note),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if input.AdminID > 0 {
		batch.CreatedBy = &input.AdminID
	}
	if isRecharge {
		batch.Purpose = cardsecretrecharge.Purpose
	}

	if s.transactions == nil {
		return nil, 0, ErrBatchCreateFailed
	}
	err = s.transactions.Transaction(func(secretRepo cardsecretcontract.Repository, batchRepo cardsecretcontract.BatchRepository) error {
		// 充值内部卡：在事务内按 product → SKU 顺序加锁重读绑定，再按重读结果校验前缀
		// （缺陷 27）。事务外读到的是快照，零库存期间同一 SKU 可能刚被改编码；复用旧对象
		// 会把旧套餐的卡写进新套餐。加锁顺序与商品侧改绑完全一致，后到的一方要么读到
		// 已改的编码而拒绝，要么被对方的有库存守卫拒绝。
		if isRecharge {
			if locker, ok := secretRepo.(cardsecretcontract.SKUBindingLocker); ok {
				lockedProduct, lockedSKUs, lockErr := locker.LockProductSKUs(input.ProductID)
				if lockErr != nil {
					return ErrCreateFailed
				}
				// 加锁重读得到的商品必须仍是充值商品：用途切换与首批入库走同一把锁，
				// 切走后这里必须拒绝，不能把内部卡写进已改为普通发货的商品。
				if lockedProduct.ID != product.ID ||
					strings.TrimSpace(lockedProduct.FulfillmentType) != constants.FulfillmentTypeGPTRecharge {
					return ErrProductSKUInvalid
				}
				var fresh *productdomain.ProductSKU
				for i := range lockedSKUs {
					if lockedSKUs[i].ID == sku.ID && lockedSKUs[i].ProductID == product.ID {
						fresh = &lockedSKUs[i]
						break
					}
				}
				if fresh == nil {
					return ErrProductSKUInvalid
				}
				sku = fresh
				batch.SKUID = fresh.ID
			}
		}
		if err := batchRepo.Create(batch); err != nil {
			return ErrBatchCreateFailed
		}
		items := make([]cardsecretdomain.Secret, 0, len(normalized))
		for _, plain := range normalized {
			row := cardsecretdomain.Secret{
				ProductID: input.ProductID,
				SKUID:     sku.ID,
				BatchID:   &batch.ID,
				Status:    cardsecretdomain.StatusAvailable,
				CreatedAt: now,
				UpdatedAt: now,
			}
			if isRecharge {
				body, err := s.rechargePolicy.Validate(product.ID, *sku, plain)
				if err != nil {
					return err
				}
				ciphertext, err := s.rechargePolicy.Seal(body)
				if err != nil {
					return ErrCreateFailed
				}
				fingerprint := s.rechargePolicy.Fingerprint(body)
				keyVersion := s.rechargePolicy.KeyVersion()
				row.Secret = ciphertext
				row.Purpose = cardsecretrecharge.Purpose
				row.Fingerprint = &fingerprint
				row.KeyVersion = &keyVersion
			} else {
				row.Secret = plain
			}
			items = append(items, row)
		}
		if err := secretRepo.CreateBatch(items); err != nil {
			if errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint) {
				return err
			}
			return ErrCreateFailed
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, cardsecretcontract.ErrDuplicateFingerprint) {
			return nil, 0, err
		}
		if errors.Is(err, ErrBatchCreateFailed) {
			return nil, 0, ErrBatchCreateFailed
		}
		// 事务内加锁重读后的校验拒绝（编码/用途已被改绑）属于入参问题，必须原样上报为
		// 可判定的业务错误，不能压成"创建失败"让管理员看到 500。
		if errors.Is(err, ErrProductSKUInvalid) {
			return nil, 0, ErrProductSKUInvalid
		}
		if errors.Is(err, cardsecretrecharge.ErrPrefixMismatch) ||
			errors.Is(err, cardsecretrecharge.ErrSKUProductMismatch) ||
			errors.Is(err, cardsecretrecharge.ErrSKUInactive) ||
			errors.Is(err, cardsecretrecharge.ErrSKUCodeUnsupported) ||
			errors.Is(err, cardsecretrecharge.ErrInvalidSecret) {
			return nil, 0, ErrInvalid
		}
		return nil, 0, ErrCreateFailed
	}
	return batch, batch.TotalCount, nil
}

// ImportCardSecretCSVInput 导入 CSV 输入
type ImportCardSecretCSVInput struct {
	ProductID   uint
	SKUID       uint
	File        *multipart.FileHeader
	BatchNo     string
	Note        string
	AdminID     uint
	Deduplicate *bool
}

// ImportCardSecretCSV 从 CSV 导入卡密
func (s *Service) ImportCardSecretCSV(input ImportCardSecretCSVInput) (*cardsecretdomain.Batch, int, error) {
	if input.ProductID == 0 || input.File == nil {
		return nil, 0, ErrInvalid
	}

	file, err := input.File.Open()
	if err != nil {
		return nil, 0, ErrImportFailed
	}
	defer file.Close()

	secrets, err := parseCSVSecrets(file)
	if err != nil {
		return nil, 0, ErrImportFailed
	}
	return s.CreateCardSecretBatch(CreateCardSecretBatchInput{
		ProductID:   input.ProductID,
		SKUID:       input.SKUID,
		Secrets:     secrets,
		BatchNo:     input.BatchNo,
		Note:        input.Note,
		Source:      constants.CardSecretSourceCSV,
		AdminID:     input.AdminID,
		Deduplicate: input.Deduplicate,
	})
}

func shouldDeduplicateCardSecrets(value *bool) bool {
	if value == nil {
		return true
	}
	return *value
}

func normalizeSecrets(values []string, deduplicate bool) []string {
	var seen map[string]struct{}
	if deduplicate {
		seen = make(map[string]struct{})
	}
	result := make([]string, 0, len(values))
	for _, val := range values {
		for _, line := range strings.Split(val, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if deduplicate {
				if _, ok := seen[trimmed]; ok {
					continue
				}
				seen[trimmed] = struct{}{}
			}
			result = append(result, trimmed)
		}
	}
	return result
}

func parseCSVSecrets(reader io.Reader) ([]string, error) {
	csvReader := csv.NewReader(reader)
	csvReader.TrimLeadingSpace = true
	var (
		secrets    []string
		headerRead bool
		secretIdx  = 0
	)
	for {
		record, err := csvReader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(record) == 0 {
			continue
		}
		if !headerRead {
			headerRead = true
			skipRow := false
			for i, col := range record {
				if strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(col, "\ufeff")), "secret") {
					secretIdx = i
					skipRow = true
					break
				}
			}
			if skipRow {
				continue
			}
		}
		if secretIdx >= len(record) {
			continue
		}
		secret := strings.TrimSpace(strings.TrimPrefix(record[secretIdx], "\ufeff"))
		if secret == "" {
			continue
		}
		secrets = append(secrets, secret)
	}
	return secrets, nil
}

func generateBatchNo() string {
	now := time.Now().Format("20060102150405")
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	return fmt.Sprintf("BATCH-%s-%04d", now, rng.Intn(10000))
}
