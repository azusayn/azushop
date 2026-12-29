package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"uuid"

	"github.com/IBM/sarama"
	"github.com/azusayn/azushop/internal/biz"
	"github.com/azusayn/azushop/internal/pkg/cache"
	"github.com/azusayn/azushop/internal/pkg/db"
	"github.com/azusayn/azushop/internal/pkg/grpcclient"
	"github.com/azusayn/azushop/internal/pkg/str"
	productv1connect "github.com/azusayn/azushop/proto/api/product/v1/v1connect"
	"github.com/azusayn/azushop/proto/conf"
	"github.com/azusayn/azutils/sql"
	"github.com/dnwe/otelsarama"
	"github.com/google/wire"
	"github.com/pgvector/pgvector-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

var ProductDataProviderSet = wire.NewSet(
	db.NewClient,
	cache.NewRedis,
	NewProductRepo,
	NewKafkaProducer,
	NewProductPublisher,
)

type ProductCreatedMessage struct {
	SkuIDs []uuid.UUID
}

const (
	productCacheTTL = time.Minute
)

type ProductRepo struct {
	db           *db.Client
	redis        *cache.Redis
	singleFlight singleflight.Group
}

func NewProductRepo(db *db.Client, redis *cache.Redis) biz.ProductRepo {
	return &ProductRepo{
		db:    db,
		redis: redis,
	}
}

func NewProductClient(config *conf.Data, propagator propagation.TextMapPropagator) (productv1connect.ProductServiceClient, error) {
	opts, err := grpcclient.NewAuthenticatedClientOptions(propagator)
	if err != nil {
		return nil, err
	}
	return grpcclient.NewServiceClient(
		productv1connect.NewProductServiceClient,
		config.GetServiceAddr().GetProduct(),
		opts,
	), nil
}

func cacheKeyListProductRes(sellerID int32, pageToken uuid.UUID, pageSize int32, productStatus biz.ProductStatus) string {
	return fmt.Sprintf("product:%d:%s:%d:%s", sellerID, pageToken.String(), pageSize, productStatus)
}

func cacheKeySellerProductSet(sellerID int32) string {
	return fmt.Sprintf("product:%d", sellerID)
}

func (repo *ProductRepo) SearchProductsByKeyword(ctx context.Context, embedding []float32, maxDistance float32) ([]*biz.Product, error) {
	v := pgvector.NewVector(embedding)
	var products []*biz.Product
	if err := repo.db.GetTransaction(ctx).
		WithContext(ctx).
		Model(&biz.Product{}).
		Where("embedding <=> ? < ?", v, maxDistance).
		Order(gorm.Expr("embedding <=> ?", v)).
		Find(&products).Error; err != nil {
		return nil, err
	}
	return products, nil
}

type sellerProducts struct {
	ID          uuid.UUID       `gorm:"column:id"`
	ProductName string          `gorm:"column:product_name"`
	Status      string          `gorm:"column:status"`
	SkuID       uuid.UUID       `gorm:"column:sku_id"`
	Attrs       json.RawMessage `gorm:"column:attrs"`
	ImageData   string          `gorm:"column:image_data"`
	UnitPrice   string          `gorm:"column:unit_price"`
}

func (repo *ProductRepo) ListProductsBySellerID(
	ctx context.Context,
	sellerID int32,
	pageToken uuid.UUID,
	pageSize int32,
	productStatus biz.ProductStatus,
) ([]*biz.Product, error) {
	resultKey := cacheKeyListProductRes(sellerID, pageToken, pageSize, productStatus)
	if cachedProducts, found := cache.GetCache[[]*biz.Product](ctx, repo.redis, resultKey); found {
		return cachedProducts, nil
	}

	sfKey := strconv.FormatInt(int64(sellerID), 10)
	v, err, _ := repo.singleFlight.Do(sfKey, func() (any, error) {
		query := repo.db.GetTransaction(ctx).WithContext(ctx).
			Table("products AS p").
			Select(`
			p.id,
			p.product_name,
			p.status,
			s.id AS sku_id,
			s.attrs,
			COALESCE(s.image_data, '') AS image_data,
			s.unit_price
		`).
			Joins("JOIN skus AS s ON s.product_id = p.id AND s.deleted_at IS NULL").
			Where("p.id > ? AND p.seller_id = ?", pageToken, sellerID).
			Order("p.id").
			Limit(int(pageSize))
		if productStatus != biz.ProductStatusUnspecified {
			query = query.Where("p.status = ?", productStatus)
		}
		var products []sellerProducts
		if err := query.Scan(&products).Error; err != nil {
			return nil, err
		}
		return products, nil
	})
	if err != nil {
		return nil, err
	}

	sellerProducts, ok := v.([]sellerProducts)
	if !ok {
		return nil, errors.New("failed to convert type any to type sellerProduct")
	}

	products := convertToBizProducts(sellerID, sellerProducts)

	cache.SetCache(ctx, repo.redis, resultKey, products, productCacheTTL)
	cache.SetCacheSAdd(ctx, repo.redis, cacheKeySellerProductSet(sellerID), resultKey)

	return products, nil
}

func convertToBizProducts(sellerID int32, sellerProducts []sellerProducts) []*biz.Product {
	m := make(map[uuid.UUID][]*biz.Sku)
	var products []*biz.Product
	for _, row := range sellerProducts {
		sku := &biz.Sku{
			ID:        row.SkuID,
			Attrs:     row.Attrs,
			ImageData: row.ImageData,
			UnitPrice: biz.Numeric(row.UnitPrice),
			ProductID: row.ID,
		}
		if skus, ok := m[row.ID]; ok {
			m[row.ID] = append(skus, sku)
			continue
		}
		products = append(products, &biz.Product{
			ID:          row.ID,
			ProductName: row.ProductName,
			SellerID:    sellerID,
			Status:      biz.ProductStatus(row.Status),
		})
		m[row.ID] = []*biz.Sku{sku}
	}
	for _, p := range products {
		p.Skus = m[p.ID]
	}
	return products
}

// TODO(2): instead of invalidating all caches for a seller, use cache versioning
// strategy so old entries expire naturally after TTL.
func delProductCaches(ctx context.Context, r *cache.Redis, setKeys []string) {
	for _, setKey := range setKeys {
		mems, ok := cache.GetCacheSMembers(ctx, r, setKey)
		if !ok {
			continue
		}
		cache.DelCache(ctx, r, mems...)
		cache.DelCache(ctx, r, setKey)
	}
}

func (repo *ProductRepo) BatchCreateProducts(ctx context.Context, products []*biz.Product) ([]*biz.Product, error) {
	productsColNames := []string{"id", "product_name", "description", "seller_id", "status", "embedding"}
	productsRowValues := make([][]any, 0, len(products))
	skusColNames := []string{"id", "product_id", "attrs", "image_data", "unit_price"}
	skusRowValues := make([][]any, 0)
	for _, p := range products {
		productID := uuid.NewV7()
		p.ID = productID
		var embeddingVal any
		if len(p.Embedding.Slice()) > 0 {
			v := p.Embedding
			embeddingVal = &v
		}
		productsRowValues = append(productsRowValues, []any{productID, p.ProductName, p.Description, p.SellerID, p.Status, embeddingVal})
		for _, s := range p.Skus {
			skuID := uuid.NewV7()
			s.ID = skuID
			s.ProductID = p.ID
			skusRowValues = append(skusRowValues, []any{s.ID, p.ID, s.Attrs, s.ImageData, s.UnitPrice})
		}
	}

	stmtP, valuesP := sql.BuildBatchInsertSQL("products", productsColNames, productsRowValues)
	if err := repo.db.GetTransaction(ctx).Exec(stmtP, valuesP...).Error; err != nil {
		return nil, err
	}
	stmtS, valuesS := sql.BuildBatchInsertSQL("skus", skusColNames, skusRowValues)
	if err := repo.db.GetTransaction(ctx).Exec(stmtS, valuesS...).Error; err != nil {
		return nil, err
	}
	return products, nil
}

func (repo *ProductRepo) ClearSellerProductCaches(ctx context.Context, sellerIDs []int32) {
	ss := str.NewStringSet()
	for _, sellerID := range sellerIDs {
		ss.Insert(cacheKeySellerProductSet(sellerID))
	}
	delProductCaches(ctx, repo.redis, ss.ToSlice())
}

func (repo *ProductRepo) BatchUpdateProducts(ctx context.Context, products []*biz.Product, paths []string) error {
	if len(products) == 0 || len(paths) == 0 {
		return nil
	}

	ss := str.NewStringSet()

	lenPaths := len(paths)
	productIds := make([]any, 0, len(products))
	productNames := make([]any, 0, len(products))
	skuIDs := make([]any, 0)
	attrs := make([]any, 0)
	unitPrices := make([]any, 0)

	for _, product := range products {
		productIds = append(productIds, product.ID)
		ss.Insert(cacheKeySellerProductSet(product.SellerID))
		for _, path := range paths {
			switch path {
			case "product_name":
				productNames = append(productNames, product.ProductName)
			case "skus":
				if len(product.Skus) == 0 {
					return errors.New("empty skus")
				}
				for _, pSku := range product.Skus {
					skuIDs = append(skuIDs, pSku.ID)
					attrs = append(attrs, pSku.Attrs)
					unitPrices = append(unitPrices, pSku.UnitPrice)
				}
			}
		}
	}

	if err := repo.db.Transaction(ctx, func(ctx context.Context) error {
		// table 'products'
		productColNames := make([]string, 0, lenPaths+1)
		productColVals := make([][]any, 0, lenPaths+1)
		productColTypes := []string{"::UUID"}
		productColNames = append(productColNames, "id")
		productColVals = append(productColVals, productIds)
		if len(productNames) != 0 {
			productColNames = append(productColNames, "product_name")
			productColVals = append(productColVals, productNames)
			productColTypes = append(productColTypes, "")
		}
		if len(productColNames) != 0 {
			stmt, values := sql.BuildBatchUpdateSQL("products", productColNames, productColTypes, productColVals)
			if err := repo.db.GetTransaction(ctx).Exec(stmt, values...).Error; err != nil {
				return err
			}
		}

		// table skus
		skuColNames := []string{"id"}
		skuColTypes := []string{"::UUID"}
		skuColVals := [][]any{skuIDs}
		if len(attrs) != 0 && len(unitPrices) != 0 {
			skuColNames = append(skuColNames, "attrs", "unit_price")
			skuColVals = append(skuColVals, attrs, unitPrices)
			skuColTypes = append(skuColTypes, "::JSON", "::NUMERIC(10,2)")
		}
		if len(skuColNames) != 0 {
			stmt, values := sql.BuildBatchUpdateSQL("skus", skuColNames, skuColTypes, skuColVals)
			stmt = strings.TrimSpace(stmt) + " AND skus.deleted_at IS NULL"
			if err := repo.db.GetTransaction(ctx).Exec(stmt, values...).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	delProductCaches(ctx, repo.redis, ss.ToSlice())
	return nil
}

func (repo *ProductRepo) BatchGetSkuDetails(
	ctx context.Context,
	skuIDs []uuid.UUID,
	pageToken uuid.UUID,
	pageSize int32,
) ([]*biz.SkuDetail, error) {
	stmt := `
		SELECT
			p.product_name,
			s.id,
			s.product_id,
			s.attrs,
			COALESCE(s.image_data, '') AS image_data,
			s.unit_price
		FROM skus s
		JOIN products p ON p.id = s.product_id
		WHERE s.id IN (%s) AND s.id > $1 AND s.deleted_at IS NULL
		ORDER BY s.id
		LIMIT $2
	`
	var args []string
	values := []any{pageToken, pageSize}
	for i, skuID := range skuIDs {
		args = append(args, fmt.Sprintf("$%d", i+3))
		values = append(values, skuID)
	}
	stmt = fmt.Sprintf(stmt, strings.Join(args, ","))
	rows, err := repo.db.GetTransaction(ctx).WithContext(ctx).Raw(stmt, values...).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var skus []*biz.SkuDetail
	for rows.Next() {
		var skuDetail biz.SkuDetail
		if err := rows.Scan(
			&skuDetail.ProductName,
			&skuDetail.Sku.ID,
			&skuDetail.Sku.ProductID,
			&skuDetail.Sku.Attrs,
			&skuDetail.Sku.ImageData,
			&skuDetail.Sku.UnitPrice,
		); err != nil {
			return nil, err
		}
		skus = append(skus, &skuDetail)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return skus, nil
}

func (repo *ProductRepo) GetProductByID(ctx context.Context, productID uuid.UUID) (*biz.Product, error) {
	var product biz.Product
	if err := repo.db.GetTransaction(ctx).WithContext(ctx).
		Table("products").
		Select("id", "product_name", "seller_id", "status", "description").
		Where("id = ?", productID).
		Take(&product).Error; err != nil {
		return nil, err
	}
	return &product, nil
}

func (repo *ProductRepo) AddSKUs(ctx context.Context, productID uuid.UUID, skus []*biz.Sku) ([]*biz.Sku, error) {
	skusColNames := []string{"id", "product_id", "attrs", "image_data", "unit_price"}
	skusRowValues := make([][]any, 0, len(skus))
	for _, s := range skus {
		skuID := uuid.NewV7()
		s.ID = skuID
		s.ProductID = productID
		skusRowValues = append(skusRowValues, []any{s.ID, productID, s.Attrs, s.ImageData, s.UnitPrice})
	}
	stmt, values := sql.BuildBatchInsertSQL("skus", skusColNames, skusRowValues)
	if err := repo.db.GetTransaction(ctx).Exec(stmt, values...).Error; err != nil {
		return nil, err
	}
	return skus, nil
}

func (repo *ProductRepo) ListSkuSellers(ctx context.Context, skuIDs []uuid.UUID) (map[uuid.UUID]int32, error) {
	type skuSeller struct {
		ID       uuid.UUID `gorm:"column:id"`
		SellerID int32     `gorm:"column:seller_id"`
	}
	var rows []skuSeller
	if err := repo.db.GetTransaction(ctx).WithContext(ctx).
		Table("skus AS s").
		Select("s.id", "p.seller_id").
		Joins("JOIN products AS p ON p.id = s.product_id").
		Where("s.id IN ? AND s.deleted_at IS NULL", skuIDs).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	sellers := make(map[uuid.UUID]int32, len(rows))
	for _, row := range rows {
		sellers[row.ID] = row.SellerID
	}
	return sellers, nil
}

func (repo *ProductRepo) DeleteSKUs(ctx context.Context, skuIDs []uuid.UUID) error {
	res := repo.db.GetTransaction(ctx).WithContext(ctx).
		Table("skus").
		Where("id IN ? AND deleted_at IS NULL", skuIDs).
		Update("deleted_at", time.Now())
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != int64(len(skuIDs)) {
		return errors.New("some skus not found")
	}
	return nil
}

type ProductPublisher struct {
	kafkaProducer *KafkaProducer
}

func NewProductPublisher(producer *KafkaProducer) biz.ProductPublisher {
	return &ProductPublisher{kafkaProducer: producer}
}

func (p *ProductPublisher) PublishProductCreated(ctx context.Context, skuIDs []uuid.UUID) error {
	producer := p.kafkaProducer.syncProducer
	if producer == nil {
		return errors.New("nil producer")
	}
	msg := ProductCreatedMessage{
		SkuIDs: skuIDs,
	}
	bytes, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	prodMsg := &sarama.ProducerMessage{
		Topic: string(biz.KafkaTopicProductCreated),
		Value: sarama.ByteEncoder(bytes),
	}
	otel.GetTextMapPropagator().Inject(ctx, otelsarama.NewProducerMessageCarrier(prodMsg))
	_, _, err = producer.SendMessage(prodMsg)
	return err
}
