package biz

import (
	"context"
	"encoding/json"
	"fmt"

	"uuid"

	"github.com/azusayn/azushop/internal/pkg/db"
	"github.com/azusayn/azushop/internal/pkg/outbox"
	"github.com/azusayn/azushop/proto/conf"
	"github.com/azusayn/azutils/aigateway"
	"github.com/azusayn/azutils/validate"
	"github.com/pgvector/pgvector-go"
	"github.com/pkg/errors"
	"github.com/samber/lo"
)

type ProductStatus string

const (
	ProductStatusUnspecified ProductStatus = "unspecified"
	ProductStatusDraft       ProductStatus = "draft"
	ProductStatusPending     ProductStatus = "pending"
	ProductStatusActive      ProductStatus = "active"
	ProductStatusOffline     ProductStatus = "offline"
)

const productEmbeddingFmt = "Title: %s\nDescription: %s"

type Numeric string

type Sku struct {
	ID        uuid.UUID
	ProductID uuid.UUID
	// map[string]string
	Attrs     json.RawMessage
	ImageData string
	UnitPrice Numeric
}

type SkuDetail struct {
	Sku         Sku
	ProductName string
}

type Product struct {
	ID          uuid.UUID
	ProductName string
	SellerID    int32
	Status      ProductStatus
	Skus        []*Sku
	Description string
	Embedding   pgvector.Vector
}

type ProductRepo interface {
	SearchProductsByKeyword(ctx context.Context, embedding []float32, maxDistance float32) ([]*Product, error)
	ListProductsBySellerID(ctx context.Context, sellerID int32, pageToken uuid.UUID, pageSize int32, productStatus ProductStatus) ([]*Product, error)
	BatchCreateProducts(ctx context.Context, product []*Product) ([]*Product, error)
	BatchUpdateProducts(ctx context.Context, product []*Product, paths []string) error
	BatchGetSkuDetails(ctx context.Context, skuIDs []uuid.UUID, pageToken uuid.UUID, pageSize int32) ([]*SkuDetail, error)
	GetProductByID(ctx context.Context, productID uuid.UUID) (*Product, error)
	ListProductsByIDs(ctx context.Context, productIDs []uuid.UUID) ([]*Product, error)
	AddSKUs(ctx context.Context, productID uuid.UUID, skus []*Sku) ([]*Sku, error)
	ListSkuSellers(ctx context.Context, skuIDs []uuid.UUID) (map[uuid.UUID]int32, error)
	DeleteSKUs(ctx context.Context, skuIDs []uuid.UUID) error
	DeleteProducts(ctx context.Context, productIDs []uuid.UUID) ([]uuid.UUID, error)
	ClearSellerProductCaches(ctx context.Context, sellerIDs []int32)
}

type ProductPublisher interface {
	PublishProductCreated(ctx context.Context, skuIDs []uuid.UUID) error
	PublishProductDeleted(ctx context.Context, skuIDs []uuid.UUID) error
}

type ProductUsecase struct {
	repo             ProductRepo
	publisher        ProductPublisher
	embeddingService aigateway.EmbeddingService
	embeddingModel   string
	db               *db.Client
	outbox           *outbox.Outbox
}

func NewProductUsecase(
	repo ProductRepo,
	publisher ProductPublisher,
	db *db.Client,
	config *conf.Data,
) *ProductUsecase {
	embeddingAPI := config.GetEmbeddingApi()
	provider := aigateway.NewOpenAICompatibleProvider(aigateway.BaseProvider{
		BaseURL: embeddingAPI.GetEndpoint(),
		APIKey:  embeddingAPI.GetSecret(),
	})
	uc := &ProductUsecase{
		repo:             repo,
		publisher:        publisher,
		embeddingService: aigateway.NewOpenAICompatileClient(provider).Embedding,
		embeddingModel:   embeddingAPI.GetModel(),
		db:               db,
	}
	uc.outbox = outbox.NewOutbox(
		uc.buildDispatchFunc(),
		outbox.NewOutboxStore(config.GetServiceName(), db),
	)
	return uc
}

// used by listSellerProducts()
func productStatusFilter(productStatus ProductStatus, sellerID, userID int32, role UserRole) ProductStatus {
	switch role {
	case UserRoleAdministrator:
		return productStatus

	case UserRoleMerchant:
		if sellerID == userID {
			return productStatus
		}
		return ProductStatusActive

	case UserRoleCustomer:
		return ProductStatusActive

	default:
	}
	return ProductStatusUnspecified
}

// TODO(3): product quantity limits.
func (uc *ProductUsecase) BatchCheckProducts(products []*Product) error {
	nc := validate.NewNameChecker(
		validate.WithLengthLimit(1, 50),
		validate.WithAllowSpace(),
		validate.WithAllowPunct(),
	)
	if len(products) == 0 {
		return errors.New("empty products")
	}
	for _, p := range products {
		if err := nc.BasicCheck(p.ProductName); err != nil {
			return err
		}
		if len(p.Skus) == 0 {
			return fmt.Errorf("empty skus for product %q", p.ProductName)
		}
	}
	return nil
}

// userID is the user calling the API.
func (uc *ProductUsecase) ListSellerProducts(
	ctx context.Context,
	sellerID int32,
	pageToken uuid.UUID,
	// TODO(0): implement a paginator. refer to openai-go SDK.
	pageSize int32,
	productStatus ProductStatus,
	userID int32,
	userRole UserRole,
) ([]*Product, error) {
	productStatus = productStatusFilter(productStatus, sellerID, userID, userRole)
	products, err := uc.repo.ListProductsBySellerID(ctx, sellerID, pageToken, pageSize, productStatus)
	if err != nil {
		return nil, err
	}
	return products, nil
}

func productsFilter(products []*Product, userID int32, role UserRole) ([]*Product, error) {
	switch role {
	case UserRoleAdministrator:
		// TODO(3): pass seller ID in...
		return products, nil
	case UserRoleMerchant:
		for _, p := range products {
			p.SellerID = userID
			p.Status = ProductStatusOffline
		}
		return products, nil
	default:
	}
	return nil, fmt.Errorf("role %q doesn't have the permissions to operate products", role)
}

func (uc *ProductUsecase) createEmbeddings(ctx context.Context, texts []string) ([]pgvector.Vector, error) {
	resp, err := uc.embeddingService.Create(ctx, aigateway.CreateEmbeddingRequest{
		Model: uc.embeddingModel,
		Input: texts,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	vectors := make([]pgvector.Vector, len(resp.Embeddings))
	for i, item := range resp.Embeddings {
		vectors[i] = pgvector.NewVector(item.Vector)
	}
	return vectors, nil
}

func (uc *ProductUsecase) SearchProducts(ctx context.Context, keyword string, maxDistance float32, pageToken uuid.UUID, pageSize int32) ([]*Product, error) {
	embeddings, err := uc.createEmbeddings(ctx, []string{keyword})
	if err != nil {
		return nil, errors.Wrap(err, "failed to create embeddings")
	}
	if len(embeddings) != 1 {
		return nil, errors.New("invalid embeddings dimension")
	}
	return uc.repo.SearchProductsByKeyword(ctx, embeddings[0].Slice(), maxDistance)
}

func (uc *ProductUsecase) BatchCreateProducts(
	ctx context.Context,
	products []*Product,
	userID int32,
	userRole UserRole,
) ([]*Product, error) {
	products, err := productsFilter(products, userID, userRole)
	if err != nil {
		return nil, err
	}

	embeddingInputs := lo.Map(products, func(p *Product, _ int) string {
		return fmt.Sprintf(productEmbeddingFmt, p.ProductName, p.Description)
	})

	// generate embedding by product names.
	embeddings, err := uc.createEmbeddings(ctx, embeddingInputs)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create embeddings")
	}
	for i, p := range products {
		p.Embedding = embeddings[i]
	}

	var createdProds []*Product
	err = uc.db.Transaction(ctx, func(ctx context.Context) error {
		var err error
		createdProds, err = uc.repo.BatchCreateProducts(ctx, products)
		if err != nil {
			return err
		}
		var skuIDs []uuid.UUID
		for _, p := range createdProds {
			for _, s := range p.Skus {
				skuIDs = append(skuIDs, s.ID)
			}
		}
		payload, err := json.Marshal(ProductCreatedMessage{SkuIDs: skuIDs})
		if err != nil {
			return err
		}
		return uc.outbox.Save(ctx, string(outboxEventProductCreated), payload)
	})
	if err != nil {
		return nil, err
	}

	seen := make(map[int32]struct{}, len(createdProds))
	sellerIDs := make([]int32, 0, len(createdProds))
	for _, p := range createdProds {
		if _, ok := seen[p.SellerID]; ok {
			continue
		}
		seen[p.SellerID] = struct{}{}
		sellerIDs = append(sellerIDs, p.SellerID)
	}
	uc.repo.ClearSellerProductCaches(ctx, sellerIDs)
	return createdProds, nil
}

func (uc *ProductUsecase) HandleOutboxMessages(ctx context.Context) error {
	return uc.outbox.Run(ctx)
}

func (uc *ProductUsecase) dispatchOutboxMessage(ctx context.Context, message *outbox.OutboxMessage) error {
	switch OutboxEventType(message.EventType) {
	case outboxEventProductCreated:
		var msg ProductCreatedMessage
		if err := json.Unmarshal(message.Payload, &msg); err != nil {
			return err
		}
		return uc.publisher.PublishProductCreated(ctx, msg.SkuIDs)
	case outboxEventProductDeleted:
		var msg ProductDeletedMessage
		if err := json.Unmarshal(message.Payload, &msg); err != nil {
			return err
		}
		return uc.publisher.PublishProductDeleted(ctx, msg.SkuIDs)
	default:
	}
	return fmt.Errorf("unknown event type %q", message.EventType)
}

func (uc *ProductUsecase) buildDispatchFunc() outbox.DispatchFunc {
	return func(ctx context.Context, message *outbox.OutboxMessage) error {
		return uc.dispatchOutboxMessage(ctx, message)
	}
}

func (uc *ProductUsecase) BatchUpdateProducts(
	ctx context.Context,
	products []*Product,
	paths []string,
	userID int32,
	userRole UserRole,
) error {
	if err := checkProductOperator(userRole); err != nil {
		return err
	}
	if len(products) == 0 {
		return errors.New("empty products")
	}

	productIDs := make([]uuid.UUID, 0, len(products))
	for _, p := range products {
		productIDs = append(productIDs, p.ID)
	}
	existing, err := uc.repo.ListProductsByIDs(ctx, productIDs)
	if err != nil {
		return err
	}
	if len(existing) != len(productIDs) {
		return errors.New("some products not found")
	}
	sellers := make(map[uuid.UUID]int32, len(existing))
	for _, p := range existing {
		sellers[p.ID] = p.SellerID
	}
	seen := make(map[int32]struct{}, len(existing))
	sellerIDs := make([]int32, 0, len(existing))
	for _, p := range products {
		sellerID, ok := sellers[p.ID]
		if !ok {
			return errors.New("some products not found")
		}
		if userRole == UserRoleMerchant && sellerID != userID {
			return fmt.Errorf("product %s does not belong to seller %d", p.ID, userID)
		}
		p.SellerID = sellerID
		if _, ok := seen[sellerID]; ok {
			continue
		}
		seen[sellerID] = struct{}{}
		sellerIDs = append(sellerIDs, sellerID)
	}
	if err := uc.repo.BatchUpdateProducts(ctx, products, paths); err != nil {
		return err
	}
	uc.repo.ClearSellerProductCaches(ctx, sellerIDs)
	return nil
}

func (uc *ProductUsecase) BatchGetSkuDetails(ctx context.Context, skuIDs []uuid.UUID, pageToken uuid.UUID, pageSize int32) ([]*SkuDetail, error) {
	return uc.repo.BatchGetSkuDetails(ctx, skuIDs, pageToken, pageSize)
}

func checkProductOperator(role UserRole) error {
	switch role {
	case UserRoleAdministrator, UserRoleMerchant:
		return nil
	default:
	}
	return fmt.Errorf("role %q doesn't have the permissions to operate products", role)
}

func (uc *ProductUsecase) AddSKUs(
	ctx context.Context,
	productID uuid.UUID,
	skus []*Sku,
	userID int32,
	userRole UserRole,
) error {
	if err := checkProductOperator(userRole); err != nil {
		return err
	}
	if len(skus) == 0 {
		return errors.New("empty skus")
	}

	product, err := uc.repo.GetProductByID(ctx, productID)
	if err != nil {
		return err
	}
	if userRole == UserRoleMerchant && product.SellerID != userID {
		return fmt.Errorf("product %s does not belong to seller %d", productID, userID)
	}

	err = uc.db.Transaction(ctx, func(ctx context.Context) error {
		createdSkus, err := uc.repo.AddSKUs(ctx, productID, skus)
		if err != nil {
			return err
		}
		skuIDs := make([]uuid.UUID, 0, len(createdSkus))
		for _, s := range createdSkus {
			skuIDs = append(skuIDs, s.ID)
		}
		payload, err := json.Marshal(ProductCreatedMessage{SkuIDs: skuIDs})
		if err != nil {
			return err
		}
		return uc.outbox.Save(ctx, string(outboxEventProductCreated), payload)
	})
	if err != nil {
		return err
	}
	uc.repo.ClearSellerProductCaches(ctx, []int32{product.SellerID})
	return nil
}

func (uc *ProductUsecase) DeleteSKUs(
	ctx context.Context,
	skuIDs []uuid.UUID,
	userID int32,
	userRole UserRole,
) error {
	if err := checkProductOperator(userRole); err != nil {
		return err
	}
	if len(skuIDs) == 0 {
		return errors.New("empty sku IDs")
	}

	var sellerIDs []int32
	err := uc.db.Transaction(ctx, func(ctx context.Context) error {
		sellers, err := uc.repo.ListSkuSellers(ctx, skuIDs)
		if err != nil {
			return err
		}
		if len(sellers) != len(skuIDs) {
			return errors.New("some skus not found")
		}

		seen := make(map[int32]struct{}, len(sellers))
		for _, skuID := range skuIDs {
			sellerID, ok := sellers[skuID]
			if !ok {
				return errors.New("some skus not found")
			}
			if userRole == UserRoleMerchant && sellerID != userID {
				return fmt.Errorf("sku %s does not belong to seller %d", skuID, userID)
			}
			if _, ok := seen[sellerID]; ok {
				continue
			}
			seen[sellerID] = struct{}{}
			sellerIDs = append(sellerIDs, sellerID)
		}
		if err := uc.repo.DeleteSKUs(ctx, skuIDs); err != nil {
			return err
		}
		payload, err := json.Marshal(ProductDeletedMessage{SkuIDs: skuIDs})
		if err != nil {
			return err
		}
		return uc.outbox.Save(ctx, string(outboxEventProductDeleted), payload)
	})
	if err != nil {
		return err
	}
	uc.repo.ClearSellerProductCaches(ctx, sellerIDs)
	return nil
}

func (uc *ProductUsecase) DeleteProducts(
	ctx context.Context,
	productIDs []uuid.UUID,
	userID int32,
	userRole UserRole,
) error {
	if err := checkProductOperator(userRole); err != nil {
		return err
	}
	if len(productIDs) == 0 {
		return errors.New("empty product IDs")
	}

	var sellerIDs []int32
	err := uc.db.Transaction(ctx, func(ctx context.Context) error {
		products, err := uc.repo.ListProductsByIDs(ctx, productIDs)
		if err != nil {
			return err
		}
		if len(products) != len(productIDs) {
			return errors.New("some products not found")
		}

		seen := make(map[int32]struct{}, len(products))
		found := make(map[uuid.UUID]int32, len(products))
		for _, p := range products {
			found[p.ID] = p.SellerID
		}
		for _, productID := range productIDs {
			sellerID, ok := found[productID]
			if !ok {
				return errors.New("some products not found")
			}
			if userRole == UserRoleMerchant && sellerID != userID {
				return fmt.Errorf("product %s does not belong to seller %d", productID, userID)
			}
			if _, ok := seen[sellerID]; ok {
				continue
			}
			seen[sellerID] = struct{}{}
			sellerIDs = append(sellerIDs, sellerID)
		}

		skuIDs, err := uc.repo.DeleteProducts(ctx, productIDs)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(ProductDeletedMessage{SkuIDs: skuIDs})
		if err != nil {
			return err
		}
		return uc.outbox.Save(ctx, string(outboxEventProductDeleted), payload)
	})
	if err != nil {
		return err
	}
	uc.repo.ClearSellerProductCaches(ctx, sellerIDs)
	return nil
}
