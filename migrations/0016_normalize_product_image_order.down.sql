ALTER TABLE product_images
    DROP CONSTRAINT IF EXISTS product_images_primary_order,
    DROP CONSTRAINT IF EXISTS product_images_unique_order;
