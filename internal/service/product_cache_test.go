package service

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"ecommerce/server/internal/cache"
	"ecommerce/server/internal/model"
	"ecommerce/server/internal/repository"
	"ecommerce/server/internal/storage"
)

func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set, skipping service test")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func testProductServiceWithCache(t *testing.T) (*ProductService, *cache.Cache) {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set, skipping cache test")
	}
	pool := newTestPool(t)
	repo := repository.NewProductRepo(pool)

	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:16379"
	}
	c, err := cache.New(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		t.Skipf("redis not reachable, skipping: %v", err)
	}

	return NewProductService(repo).WithCache(c), c
}

// deadCache fails instantly, simulating Redis being down (fail-open, PRD H).
type deadCache struct{}

func (deadCache) Get(ctx context.Context, key string) ([]byte, error) {
	return nil, errors.New("redis down")
}
func (deadCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return errors.New("redis down")
}
func (deadCache) Delete(ctx context.Context, keys ...string) error { return errors.New("redis down") }
func (deadCache) InvalidatePrefix(ctx context.Context, prefix string) error {
	return errors.New("redis down")
}

// TestProductListCacheHitMiss: first call misses and fills the cache, the
// second returns from Redis (same product id, no DB round-trip needed).
func TestProductListCacheHitMiss(t *testing.T) {
	svc, c := testProductServiceWithCache(t)
	ctx := context.Background()

	prod := seedServiceProduct(t, svc, "Cache Hit Test", 45000, 7)
	defer svc.products.SoftDelete(ctx, prod.ID)

	f := ProductListFilter{Search: "Cache Hit Test", Limit: 12}
	defer c.Delete(ctx, productListKey(f))

	products, total, err := svc.List(ctx, f)
	if err != nil || total != 1 || len(products) != 1 {
		t.Fatalf("first List = %d products, total %d, err %v", len(products), total, err)
	}

	// second call must be served from cache (same results)
	products2, total2, err := svc.List(ctx, f)
	if err != nil || total2 != 1 || len(products2) != 1 {
		t.Fatalf("second List = %d products, total %d, err %v", len(products2), total2, err)
	}
	if products2[0].ID != prod.ID {
		t.Errorf("cached product id = %s, want %s", products2[0].ID, prod.ID)
	}
}

func TestProductListCacheInvalidatedOnMutation(t *testing.T) {
	svc, c := testProductServiceWithCache(t)
	ctx := context.Background()

	prod := seedServiceProduct(t, svc, "Cache Inval Test", 45000, 7)
	defer svc.products.SoftDelete(ctx, prod.ID)

	f := ProductListFilter{Search: "Cache Inval Test", Limit: 12}
	if _, _, err := svc.List(ctx, f); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, productListKey(f)); err != nil {
		t.Fatalf("cache entry missing after first List: %v", err)
	}

	// update stock -> list cache wiped
	if _, err := svc.UpdateStock(ctx, prod.ID, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, productListKey(f)); err == nil {
		t.Error("list cache must be invalidated after stock update")
	}
}

// TestProductListCacheRedisDown: an unreachable Redis must not break the
// listing (fail-open, PRD H).
func TestProductListCacheRedisDown(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set, skipping cache test")
	}
	pool := newTestPool(t)
	svc := NewProductService(repository.NewProductRepo(pool)).WithCache(deadCache{})
	ctx := context.Background()
	prod := seedServiceProduct(t, svc, "Cache Down Test", 45000, 7)
	defer svc.products.SoftDelete(ctx, prod.ID)

	products, total, err := svc.List(ctx, ProductListFilter{Search: "Cache Down Test", Limit: 12})
	if err != nil {
		t.Fatalf("List with Redis down returned error: %v", err)
	}
	if total != 1 || len(products) != 1 {
		t.Errorf("List with Redis down = %d products, total %d, want 1/1", len(products), total)
	}
}

// TestProductDetailCacheHitMiss: first call misses and fills the detail
// cache, the second returns from Redis (same product).
func TestProductDetailCacheHitMiss(t *testing.T) {
	svc, c := testProductServiceWithCache(t)
	ctx := context.Background()

	prod := seedServiceProduct(t, svc, "Detail Hit Test", 45000, 7)
	defer svc.products.SoftDelete(ctx, prod.ID)
	key := productDetailKey(prod.ID)
	defer c.Delete(ctx, key)

	got, err := svc.GetDetail(ctx, prod.ID)
	if err != nil || got.ID != prod.ID {
		t.Fatalf("first GetDetail = %+v, err %v", got, err)
	}
	got2, err := svc.GetDetail(ctx, prod.ID)
	if err != nil || got2.ID != prod.ID || got2.Name != "Detail Hit Test" {
		t.Fatalf("second GetDetail = %+v, err %v", got2, err)
	}
	if _, err := c.Get(ctx, key); err != nil {
		t.Errorf("detail cache entry missing after first GetDetail: %v", err)
	}
}

// TestProductDetailCacheInvalidatedTargeted: mutating one product deletes
// only its detail key (and the list prefix), never another product's.
func TestProductDetailCacheInvalidatedTargeted(t *testing.T) {
	svc, c := testProductServiceWithCache(t)
	ctx := context.Background()

	a := seedServiceProduct(t, svc, "Detail Inval A", 45000, 7)
	b := seedServiceProduct(t, svc, "Detail Inval B", 45000, 7)
	defer svc.products.SoftDelete(ctx, a.ID)
	defer svc.products.SoftDelete(ctx, b.ID)

	keyA, keyB := productDetailKey(a.ID), productDetailKey(b.ID)
	defer c.Delete(ctx, keyA, keyB)

	if _, err := svc.GetDetail(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetDetail(ctx, b.ID); err != nil {
		t.Fatal(err)
	}

	// stock update on A invalidates A only
	if _, err := svc.UpdateStock(ctx, a.ID, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, keyA); err == nil {
		t.Error("detail cache for A must be invalidated after A's stock update")
	}
	if _, err := c.Get(ctx, keyB); err != nil {
		t.Error("detail cache for B must survive A's stock update (targeted invalidation)")
	}
}

// TestProductDetailCacheRedisDown: unreachable Redis must not break detail
// fetching (fail-open, PRD H).
func TestProductDetailCacheRedisDown(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set, skipping cache test")
	}
	pool := newTestPool(t)
	svc := NewProductService(repository.NewProductRepo(pool)).WithCache(deadCache{})
	ctx := context.Background()
	prod := seedServiceProduct(t, svc, "Detail Down Test", 45000, 7)
	defer svc.products.SoftDelete(ctx, prod.ID)

	got, err := svc.GetDetail(ctx, prod.ID)
	if err != nil {
		t.Fatalf("GetDetail with Redis down returned error: %v", err)
	}
	if got.ID != prod.ID {
		t.Errorf("GetDetail with Redis down = %s, want %s", got.ID, prod.ID)
	}
}

// seedServiceProduct creates an active product via the service.
func seedServiceProduct(t *testing.T, svc *ProductService, name string, price, stock int64) *model.Product {
	t.Helper()
	p, err := svc.Create(context.Background(), ProductInput{Name: name, Price: price, Stock: stock})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateStatus(context.Background(), p.ID, true); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProductAdminReadsDoNotUsePublicCache(t *testing.T) {
	svc, cache := testProductServiceWithCache(t)
	ctx := context.Background()

	active := seedServiceProduct(t, svc, "Admin cache isolation active", 10000, 1)
	inactive := seedServiceProduct(t, svc, "Admin cache isolation inactive", 10000, 1)
	t.Cleanup(func() {
		for _, id := range []string{active.ID, inactive.ID} {
			if err := svc.products.SoftDelete(ctx, id); err != nil {
				t.Errorf("cleanup product: %v", err)
			}
		}
	})
	if _, err := svc.UpdateStatus(ctx, inactive.ID, false); err != nil {
		t.Fatal(err)
	}
	filter := ProductListFilter{Search: "Admin cache isolation", Limit: 12}
	t.Cleanup(func() {
		if err := cache.Delete(ctx, productListKey(filter), productDetailKey(inactive.ID)); err != nil {
			t.Errorf("cleanup cache: %v", err)
		}
	})

	public, total, err := svc.List(ctx, filter)
	if err != nil || total != 1 || len(public) != 1 || public[0].ID != active.ID {
		t.Fatalf("public listing = %v, total = %d, err = %v", public, total, err)
	}
	admin, total, err := svc.ListAdmin(ctx, filter.Search, "", "", 12, 0)
	if err != nil || total != 2 || len(admin) != 2 {
		t.Fatalf("admin listing = %v, total = %d, err = %v", admin, total, err)
	}
	detail, err := svc.GetAdminDetail(ctx, inactive.ID)
	if err != nil || detail.IsActive {
		t.Fatalf("admin detail = %v, err = %v", detail, err)
	}
	public, total, err = svc.List(ctx, filter)
	if err != nil || total != 1 || len(public) != 1 || public[0].ID != active.ID {
		t.Fatalf("public listing after admin read = %v, total = %d, err = %v", public, total, err)
	}
	if _, err := svc.GetDetail(ctx, inactive.ID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("public inactive detail err = %v, want ErrNotFound", err)
	}
}

func TestProductImageMutationsInvalidateCache(t *testing.T) {
	svc, cache := testProductServiceWithCache(t)
	svc.WithStorage(storage.New("", "", "", ""))
	ctx := context.Background()
	product := seedServiceProduct(t, svc, "Image reorder cache test", 10000, 1)
	t.Cleanup(func() {
		if err := svc.products.SoftDelete(ctx, product.ID); err != nil {
			t.Errorf("cleanup product: %v", err)
		}
	})
	filter := ProductListFilter{Search: product.Name, Limit: 12}
	t.Cleanup(func() {
		if err := cache.Delete(ctx, productListKey(filter), productDetailKey(product.ID)); err != nil {
			t.Errorf("cleanup cache: %v", err)
		}
	})

	assertPrimary := func(id, url string, count int) {
		t.Helper()
		products, total, err := svc.List(ctx, filter)
		if err != nil || total != 1 || len(products) != 1 {
			t.Fatalf("list = %v, total=%d err=%v", products, total, err)
		}
		detail, err := svc.GetDetail(ctx, product.ID)
		if err != nil || len(detail.Images) != count {
			t.Fatalf("detail = %v, want %d images, err=%v", detail, count, err)
		}
		if count == 0 {
			if products[0].PrimaryImage != nil {
				t.Fatalf("empty gallery primary = %v", products[0].PrimaryImage)
			}
			return
		}
		if products[0].PrimaryImage == nil || *products[0].PrimaryImage != url ||
			detail.Images[0].ID != id || !detail.Images[0].IsPrimary {
			t.Fatalf("list/detail primary did not update: list=%v detail=%+v", products[0].PrimaryImage, detail.Images)
		}
	}
	assertPrimary("", "", 0)
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	first, err := svc.UploadImage(ctx, product.ID, "first.png", png)
	if err != nil {
		t.Fatal(err)
	}
	assertPrimary(first.ID, first.URL, 1)
	second, err := svc.UploadImage(ctx, product.ID, "second.png", png)
	if err != nil {
		t.Fatal(err)
	}
	assertPrimary(first.ID, first.URL, 2)
	if _, err := svc.ReorderImages(ctx, product.ID, []string{second.ID, first.ID}); err != nil {
		t.Fatal(err)
	}
	assertPrimary(second.ID, second.URL, 2)
	if err := svc.DeleteImage(ctx, product.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	assertPrimary(first.ID, first.URL, 1)
	if err := svc.DeleteImage(ctx, product.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	assertPrimary("", "", 0)
}
