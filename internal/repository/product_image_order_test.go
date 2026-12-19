package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"ecommerce/server/internal/model"
)

func assertGalleryOrder(t *testing.T, images []model.ProductImage) []string {
	t.Helper()
	ids := make([]string, 0, len(images))
	for i, image := range images {
		if image.DisplayOrder != i || image.IsPrimary != (i == 0) {
			t.Fatalf("image %d = %+v, want contiguous order and only first primary", i, image)
		}
		ids = append(ids, image.ID)
	}
	return ids
}

func TestConcurrentProductImageMutations(t *testing.T) {
	ctx := context.Background()
	repo := NewProductRepo(newTestPool(t))
	product, err := repo.Create(ctx, "Concurrent image product", nil, 10000, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := repo.pool.Exec(ctx, "DELETE FROM products WHERE id = $1", product.ID); err != nil {
			t.Errorf("cleanup product: %v", err)
		}
	})

	load := func() []string {
		t.Helper()
		detail, err := repo.FindAdminByID(ctx, product.ID)
		if err != nil {
			t.Fatal(err)
		}
		return assertGalleryOrder(t, detail.Images)
	}

	// All simultaneous uploads must append a unique position and create only
	// one primary even when the initial gallery is empty.
	const count = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, count)
	for i := range count {
		wg.Go(func() {
			<-start
			_, err := repo.CreateImage(ctx, product.ID, fmt.Sprintf("https://img.example.com/%d.jpg", i))
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	original := load()
	if len(original) != count {
		t.Fatalf("gallery count = %d, want %d", len(original), count)
	}

	reverse := slices.Clone(original)
	slices.Reverse(reverse)
	rotated := append(slices.Clone(original[1:]), original[0])
	start = make(chan struct{})
	results = make(chan error, 2)
	for _, ids := range [][]string{reverse, rotated} {
		wg.Go(func() {
			<-start
			_, err := repo.ReorderImages(ctx, product.ID, ids)
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	current := load()
	if !slices.Equal(current, reverse) && !slices.Equal(current, rotated) {
		t.Fatalf("concurrent reorders saved a partial order: %v", current)
	}

	// Reorder based on the old membership while an image is deleted and
	// another uploaded. It either commits first or rejects the stale order.
	start = make(chan struct{})
	reorderResult := make(chan error, 1)
	mutationResults := make(chan error, 2)
	wg.Go(func() {
		<-start
		_, err := repo.ReorderImages(ctx, product.ID, reverse)
		reorderResult <- err
	})
	wg.Go(func() {
		<-start
		mutationResults <- repo.DeleteImage(ctx, product.ID, current[0])
	})
	wg.Go(func() {
		<-start
		_, err := repo.CreateImage(ctx, product.ID, "https://img.example.com/new.jpg")
		mutationResults <- err
	})
	close(start)
	wg.Wait()
	close(mutationResults)
	for err := range mutationResults {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := <-reorderResult; err != nil && !errors.Is(err, ErrImageOrderConflict) {
		t.Fatalf("concurrent reorder error = %v", err)
	}
	final := load()
	if len(final) != count || slices.Contains(final, current[0]) {
		t.Fatalf("gallery after concurrent upload/delete/reorder = %v", final)
	}

	// A stale order must leave the latest ordering intact.
	if _, err := repo.ReorderImages(ctx, product.ID, original); !errors.Is(err, ErrImageOrderConflict) {
		t.Fatalf("stale order error = %v", err)
	}
	if got := load(); !slices.Equal(got, final) {
		t.Fatalf("stale reorder changed gallery: %v", got)
	}
}
