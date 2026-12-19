-- Normalize existing galleries before enforcing the new order invariant.
WITH ranked AS (
    SELECT id,
           (row_number() OVER (PARTITION BY product_id
                               ORDER BY display_order, created_at, id) - 1)::int AS position
    FROM product_images
)
UPDATE product_images AS image
SET display_order = ranked.position,
    is_primary = (ranked.position = 0)
FROM ranked
WHERE image.id = ranked.id;

-- Deferrable uniqueness allows an atomic swap of two image positions.
ALTER TABLE product_images
    ADD CONSTRAINT product_images_unique_order
        UNIQUE (product_id, display_order) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT product_images_primary_order
        CHECK (display_order >= 0 AND is_primary = (display_order = 0));
