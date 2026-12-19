package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	jwtpkg "ecommerce/server/internal/jwt"
	"ecommerce/server/internal/middleware"
	"ecommerce/server/internal/repository"
)

func adminProductReadRequest(h *Product, path, token string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	auth := middleware.RequireAuth(jwtpkg.New("test-secret", jwtpkg.DefaultTTL))
	admin := middleware.RequireRole("admin")
	mux.Handle("GET /admin/products", auth(admin(http.HandlerFunc(h.ListAdmin))))
	mux.Handle("GET /admin/products/{id}", auth(admin(http.HandlerFunc(h.DetailAdmin))))

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func cleanupAdminProductRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), query, args...); err != nil {
			t.Errorf("cleanup admin product test: %v", err)
		}
	})
}

func TestAdminProductReadPermissions(t *testing.T) {
	h := &Product{}
	for _, path := range []string{"/admin/products", "/admin/products/00000000-0000-0000-0000-000000000000"} {
		for _, tc := range []struct {
			name  string
			token string
			code  int
		}{
			{"unauthenticated", "", http.StatusUnauthorized},
			{"user", userToken(t, "user-id", "user"), http.StatusForbidden},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				rec := adminProductReadRequest(h, path, tc.token)
				if rec.Code != tc.code {
					t.Fatalf("status = %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
				}
			})
		}
	}
}

func TestAdminProductListFilters(t *testing.T) {
	h, pool := newProductHandler(t)
	ctx := context.Background()
	repo := repository.NewProductRepo(pool)
	category := seedCategory(t, pool, "Admin product list", "")
	cleanupAdminProductRows(t, pool, "DELETE FROM categories WHERE id = $1", category)

	search := fmt.Sprintf("admin-list-%d", time.Now().UnixNano())
	active := seedProduct(t, pool, search+" active", 12000, 4, &category)
	inactive, err := repo.Create(ctx, "Inactive product", &search, 8000, 0, &category)
	if err != nil {
		t.Fatal(err)
	}
	deleted := seedProduct(t, pool, search+" deleted", 1000, 1, &category)
	other := seedProduct(t, pool, search+" other category", 500, 1, nil)
	cleanupAdminProductRows(t, pool, "DELETE FROM products WHERE id = ANY($1)", []string{active.ID, inactive.ID, deleted.ID, other.ID})
	if _, err := repo.SetActive(ctx, inactive.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := repo.SoftDelete(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	imageURL := "https://img.example.com/admin.jpg"
	seedProductImage(t, pool, inactive.ID, imageURL, true, 0)
	cleanupAdminProductRows(t, pool, "DELETE FROM product_images WHERE product_id = $1", inactive.ID)

	token := userToken(t, "admin-id", "admin")
	base := "/admin/products?search=" + url.QueryEscape(search) + "&category_id=" + category
	type listResult struct {
		Success bool `json:"success"`
		Data    []struct {
			ID           string  `json:"id"`
			Name         string  `json:"name"`
			Price        int64   `json:"price"`
			Stock        int     `json:"stock"`
			IsActive     bool    `json:"is_active"`
			PrimaryImage *string `json:"primary_image"`
			Category     struct {
				ID string `json:"id"`
			} `json:"category"`
		} `json:"data"`
		Meta struct {
			Page       int `json:"page"`
			Limit      int `json:"limit"`
			Total      int `json:"total"`
			TotalPages int `json:"total_pages"`
		} `json:"meta"`
	}
	read := func(query string) listResult {
		t.Helper()
		rec := adminProductReadRequest(h, base+query, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var result listResult
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	both := read("")
	if !both.Success || len(both.Data) != 2 || both.Meta.Total != 2 || both.Meta.Limit != 12 {
		t.Fatalf("list = %+v, want two non-deleted matching products", both)
	}
	enabled := read("&status=active")
	if len(enabled.Data) != 1 || enabled.Data[0].ID != active.ID || !enabled.Data[0].IsActive {
		t.Fatalf("active list = %+v", enabled)
	}
	disabled := read("&status=inactive")
	if len(disabled.Data) != 1 || disabled.Data[0].ID != inactive.ID || disabled.Data[0].IsActive {
		t.Fatalf("inactive list = %+v", disabled)
	}
	item := disabled.Data[0]
	if item.Name != inactive.Name || item.Price != 8000 || item.Stock != 0 || item.Category.ID != category ||
		item.PrimaryImage == nil || *item.PrimaryImage != imageURL {
		t.Fatalf("inactive payload = %+v", item)
	}
	first, second := read("&limit=1&page=1"), read("&limit=1&page=2")
	if first.Meta.TotalPages != 2 || first.Meta.Page != 1 || second.Meta.Page != 2 ||
		len(first.Data) != 1 || len(second.Data) != 1 || first.Data[0].ID == second.Data[0].ID {
		t.Fatalf("pagination first=%+v second=%+v", first, second)
	}
}

func TestAdminProductReadInvalidQuery(t *testing.T) {
	for _, query := range []string{"status=unknown", "category_id=invalid", fmt.Sprintf("page=%d", math.MaxInt)} {
		rec := adminProductReadRequest(&Product{}, "/admin/products?"+query, userToken(t, "admin-id", "admin"))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_QUERY_PARAM") {
			t.Fatalf("query %s: status = %d, body = %s", query, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminProductDetail(t *testing.T) {
	h, pool := newProductHandler(t)
	ctx := context.Background()
	repo := repository.NewProductRepo(pool)
	category := seedCategory(t, pool, "Admin detail", "")
	cleanupAdminProductRows(t, pool, "DELETE FROM categories WHERE id = $1", category)
	description := "Inactive item details"
	product, err := repo.Create(ctx, "Detail product", &description, 12000, 4, &category)
	if err != nil {
		t.Fatal(err)
	}
	cleanupAdminProductRows(t, pool, "DELETE FROM products WHERE id = $1", product.ID)
	first := seedProductImage(t, pool, product.ID, "https://img.example.com/first.jpg", true, 0)
	second := seedProductImage(t, pool, product.ID, "https://img.example.com/second.jpg", false, 1)
	cleanupAdminProductRows(t, pool, "DELETE FROM product_images WHERE product_id = $1", product.ID)

	token := userToken(t, "admin-id", "admin")
	path := "/admin/products/" + product.ID
	if rec := adminProductReadRequest(h, path, token); rec.Code != http.StatusOK {
		t.Fatalf("active status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := repo.SetActive(ctx, product.ID, false); err != nil {
		t.Fatal(err)
	}
	rec := adminProductReadRequest(h, path, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("inactive status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			ID          string `json:"id"`
			Description string `json:"description"`
			Price       int64  `json:"price"`
			Stock       int    `json:"stock"`
			IsActive    bool   `json:"is_active"`
			Category    struct {
				ID string `json:"id"`
			} `json:"category"`
			Images []struct {
				ID        string `json:"id"`
				URL       string `json:"url"`
				IsPrimary bool   `json:"is_primary"`
				Order     int    `json:"order"`
			} `json:"images"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Success || body.Data.ID != product.ID || body.Data.IsActive || body.Data.Description != description ||
		body.Data.Price != 12000 || body.Data.Stock != 4 || body.Data.Category.ID != category {
		t.Fatalf("detail = %+v", body)
	}
	images := body.Data.Images
	if len(images) != 2 || images[0].ID != first || !images[0].IsPrimary || images[0].Order != 0 ||
		images[1].ID != second || images[1].IsPrimary || images[1].Order != 1 || images[1].URL != "https://img.example.com/second.jpg" {
		t.Fatalf("images = %+v", images)
	}
	if rec := productDetailRequest(t, h, product.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("public inactive status = %d", rec.Code)
	}
	if err := repo.SoftDelete(ctx, product.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{product.ID, "00000000-0000-0000-0000-000000000000", "invalid"} {
		rec := adminProductReadRequest(h, "/admin/products/"+id, token)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "PRODUCT_NOT_FOUND") {
			t.Fatalf("id %s: status = %d, body = %s", id, rec.Code, rec.Body.String())
		}
	}
}
