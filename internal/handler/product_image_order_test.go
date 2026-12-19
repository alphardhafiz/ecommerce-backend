package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	jwtpkg "ecommerce/server/internal/jwt"
	"ecommerce/server/internal/middleware"
	"ecommerce/server/internal/repository"
	"ecommerce/server/internal/service"
)

func reorderImagesRequest(h *Product, productID, token, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	auth := middleware.RequireAuth(jwtpkg.New("test-secret", jwtpkg.DefaultTTL))
	mux.Handle("PUT /admin/products/{id}/images/order", auth(middleware.RequireRole("admin")(http.HandlerFunc(h.ReorderImages))))

	req := httptest.NewRequest(http.MethodPut, "/admin/products/"+productID+"/images/order", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func imageOrderBody(t *testing.T, ids ...string) string {
	t.Helper()
	if ids == nil {
		ids = []string{}
	}
	body, err := json.Marshal(map[string][]string{"image_ids": ids})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestReorderProductImagesPermissions(t *testing.T) {
	h := &Product{}
	id := "00000000-0000-0000-0000-000000000000"
	for _, tc := range []struct {
		token string
		code  int
	}{
		{"", http.StatusUnauthorized},
		{userToken(t, "user-id", "user"), http.StatusForbidden},
	} {
		rec := reorderImagesRequest(h, id, tc.token, imageOrderBody(t))
		if rec.Code != tc.code {
			t.Fatalf("status = %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
		}
	}
}

func TestReorderProductImagesInvalidBody(t *testing.T) {
	h := NewProduct(service.NewProductService(nil))
	id := "00000000-0000-0000-0000-000000000000"
	token := userToken(t, "admin-id", "admin")
	for _, tc := range []struct {
		body string
		code string
	}{
		{`{`, "INVALID_REQUEST"},
		{`{}`, "VALIDATION_ERROR"},
		{`{"image_ids":null}`, "VALIDATION_ERROR"},
		{`{"image_ids":["invalid"]}`, "VALIDATION_ERROR"},
		{imageOrderBody(t, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"), "VALIDATION_ERROR"},
	} {
		rec := reorderImagesRequest(h, id, token, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("body %s: status = %d, response = %s", tc.body, rec.Code, rec.Body.String())
		}
	}
}

func TestReorderProductImages(t *testing.T) {
	h, pool := newProductHandler(t)
	ctx := context.Background()
	repo := repository.NewProductRepo(pool)
	product := seedProduct(t, pool, "Reorder product", 10000, 1, nil)
	other := seedProduct(t, pool, "Other reorder product", 10000, 1, nil)
	cleanupAdminProductRows(t, pool, "DELETE FROM products WHERE id = ANY($1)", []string{product.ID, other.ID})
	first := seedProductImage(t, pool, product.ID, "https://img.example.com/one.jpg", true, 0)
	second := seedProductImage(t, pool, product.ID, "https://img.example.com/two.jpg", false, 1)
	third := seedProductImage(t, pool, product.ID, "https://img.example.com/three.jpg", false, 2)
	foreign := seedProductImage(t, pool, other.ID, "https://img.example.com/other.jpg", true, 0)
	token := userToken(t, "admin-id", "admin")

	type imagePayload struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		IsPrimary bool   `json:"is_primary"`
		Order     int    `json:"order"`
	}
	assertImages := func(images []imagePayload, want []string) {
		t.Helper()
		if len(images) != len(want) {
			t.Fatalf("images = %+v, want %v", images, want)
		}
		for i, image := range images {
			if image.ID != want[i] || image.Order != i || image.IsPrimary != (i == 0) || image.URL == "" {
				t.Fatalf("image %d = %+v, want id=%s order=%d primary=%v", i, image, want[i], i, i == 0)
			}
		}
	}

	want := []string{third, first, second}
	for range 2 {
		rec := reorderImagesRequest(h, product.ID, token, imageOrderBody(t, want...))
		if rec.Code != http.StatusOK {
			t.Fatalf("reorder status = %d: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Success bool           `json:"success"`
			Data    []imagePayload `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !body.Success {
			t.Fatal("response did not indicate success")
		}
		assertImages(body.Data, want)
	}

	for _, ids := range [][]string{{first, second}, {third, first, foreign}, {}} {
		rec := reorderImagesRequest(h, product.ID, token, imageOrderBody(t, ids...))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "IMAGE_ORDER_CONFLICT") {
			t.Fatalf("stale / foreign order %v: status = %d, response = %s", ids, rec.Code, rec.Body.String())
		}
	}
	for _, rec := range []*httptest.ResponseRecorder{
		productDetailRequest(t, h, product.ID),
		adminProductReadRequest(h, "/admin/products/"+product.ID, token),
	} {
		if rec.Code != http.StatusOK {
			t.Fatalf("detail status = %d: %s", rec.Code, rec.Body.String())
		}
		var detail struct {
			Data struct {
				Images []imagePayload `json:"images"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		assertImages(detail.Data.Images, want)
	}
	if err := repo.SoftDelete(ctx, product.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{product.ID, "00000000-0000-0000-0000-000000000000", "invalid"} {
		rec := reorderImagesRequest(h, id, token, imageOrderBody(t, want...))
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "PRODUCT_NOT_FOUND") {
			t.Fatalf("product %s: status = %d, response = %s", id, rec.Code, rec.Body.String())
		}
	}
}

func TestReorderEmptyProductImages(t *testing.T) {
	h, pool := newProductHandler(t)
	product := seedProduct(t, pool, "Empty reorder product", 10000, 1, nil)
	cleanupAdminProductRows(t, pool, "DELETE FROM products WHERE id = $1", product.ID)
	rec := reorderImagesRequest(h, product.ID, userToken(t, "admin-id", "admin"), imageOrderBody(t))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("status = %d, response = %s", rec.Code, rec.Body.String())
	}
}
