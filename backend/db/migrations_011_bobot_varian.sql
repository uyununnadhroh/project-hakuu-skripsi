-- Setelah migrasi 010. Isi jenis tiap varian lama melalui Kelola Produk.
-- NULL berarti belum diatur, FALSE berarti tanpa topping.
SET @ddl = IF(EXISTS (
    SELECT 1 FROM information_schema.columns
    WHERE table_schema = DATABASE() AND table_name = 'product_variants'
      AND column_name = 'bertopping'
), 'SELECT 1', 'ALTER TABLE product_variants ADD COLUMN bertopping BOOLEAN NULL');
PREPARE tambah_bertopping FROM @ddl;
EXECUTE tambah_bertopping;
DEALLOCATE PREPARE tambah_bertopping;

-- Sesuaikan hanya bobot yang cocok dengan rumus lama. Pesanan dan
-- reservasi yang sudah tersimpan tetap memakai beban saat diterima.
UPDATE products
SET bobot = ROUND(0.41 * isi_topping + (isi_box - isi_topping) / 3, 2)
WHERE jenis = 'campuran' AND isi_topping > 0 AND isi_topping < isi_box
  AND bobot = ROUND(0.41 * isi_topping + (isi_box - isi_topping) / NULLIF(isi_box, 0), 2);
