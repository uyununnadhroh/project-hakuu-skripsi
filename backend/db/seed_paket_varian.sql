-- Contoh data paket pilih varian (opsional, untuk demo/pengembangan).
-- Butuh migrasi sampai migrations_011_bobot_varian.sql (atau schema.sql terbaru). Harga & varian silakan disesuaikan.
-- Aman dijalankan ulang: paket/varian yang sudah ada dilewati.
-- Bobot campuran 1 roti bertopping: 0,41 x 1 + (isi - 1) / 3.
INSERT INTO products (nama, harga, kategori, jenis, bobot, isi_box, isi_topping, maks_varian)
SELECT n.nama, n.harga, 'Paket Pilih Varian', 'campuran', ROUND(0.41 + (n.maks - 1) / 3, 2), n.maks, 1, n.maks
FROM (
  SELECT 'Paket Hemat isi 2' AS nama, 30000 AS harga, 2 AS maks
  UNION ALL SELECT 'Paket Hemat isi 3', 42000, 3
  UNION ALL SELECT 'Paket Hemat isi 4', 55000, 4
) n
WHERE NOT EXISTS (SELECT 1 FROM products p WHERE p.nama = n.nama);

-- Varian yang sama untuk ketiga paket di atas.
INSERT INTO product_variants (product_id, nama, opsi_label, opsi_pilihan, urutan, bertopping)
SELECT p.id, v.nama, v.opsi_label, v.opsi_pilihan, v.urutan, v.bertopping
FROM products p
JOIN (
  SELECT 'Coklat' AS nama, NULL AS opsi_label, NULL AS opsi_pilihan, 1 AS urutan, FALSE AS bertopping
  UNION ALL SELECT 'Keju',  NULL, NULL, 2, TRUE
  UNION ALL SELECT 'Abon',  NULL, NULL, 3, TRUE
  UNION ALL SELECT 'Meses', NULL, NULL, 4, TRUE
  UNION ALL SELECT 'Lava',  'Isian selai', JSON_ARRAY('Stroberi','Blueberry','Nanas'), 5, FALSE
) v
WHERE p.kategori = 'Paket Pilih Varian' AND p.maks_varian > 0
  AND NOT EXISTS (SELECT 1 FROM product_variants pv WHERE pv.product_id = p.id AND pv.nama = v.nama);
