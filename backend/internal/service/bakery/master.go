package bakery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"bakery-scheduler/internal/entity/bakery"

	"github.com/jmoiron/sqlx"
)

// Patokan bobot kapasitas: 1 box ISI 3 roti bertopping = 1,23 (800 box/hari
// tanpa topping vs sekitar 650 box/hari bertopping, 800/650 = 1,23). Topping
// dikerjakan per biji, jadi tiap roti bertopping berbobot 1,23/3 = 0,41. Roti
// tanpa topping dikerjakan per loyang, jadi bobotnya 1,00 per box berapa pun isinya.
const (
	isiPatokan   = 3
	bobotPatokan = 1.23
)

var jenisValid = map[string]bool{"tanpa_topping": true, "bertopping": true, "campuran": true}

// HitungBobot bobot kapasitas per box (dibulatkan 2 desimal):
//
//	tanpa topping : 1,00
//	bertopping    : 0,41 x isi box
//	campuran      : 0,41 x roti bertopping + roti tanpa topping / 3
func HitungBobot(jenis string, isi, topping int) float64 {
	perRoti := bobotPatokan / isiPatokan
	b := 1.0
	switch jenis {
	case "bertopping":
		b = perRoti * float64(isi)
	case "campuran":
		b = perRoti*float64(topping) + float64(isi-topping)/isiPatokan
	}
	return math.Round(b*100) / 100
}

func normJenis(j string) (string, error) {
	j = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(j), " ", "_"))
	if j == "" {
		return "tanpa_topping", nil
	}
	if !jenisValid[j] {
		return "", fmt.Errorf("%w: jenis harus tanpa_topping, bertopping, atau campuran", bakery.ErrValidation)
	}
	return j, nil
}

// normKomposisi memeriksa isi box dan jumlah roti bertopping sesuai jenis.
// Bertopping = semua roti bertopping, tanpa topping = 0; campuran wajib berisi
// keduanya.
func normKomposisi(jenis string, isi, topping int) (int, int, error) {
	if isi < 1 || isi > 50 {
		return 0, 0, fmt.Errorf("%w: isi box harus antara 1 dan 50 roti", bakery.ErrValidation)
	}
	switch jenis {
	case "bertopping":
		topping = isi
	case "campuran":
		if topping < 1 || topping >= isi {
			return 0, 0, fmt.Errorf("%w: produk campuran berisi roti bertopping dan tanpa topping, jadi jumlah roti bertopping harus 1 sampai %d", bakery.ErrValidation, isi-1)
		}
	default:
		topping = 0
	}
	return isi, topping, nil
}

func checkBobot(b float64) error {
	if b < 0.1 || b > 5 {
		return fmt.Errorf("%w: bobot harus antara 0,1 dan 5", bakery.ErrValidation)
	}
	return nil
}

func (s Service) categoryExists(ctx context.Context, nama string) (bool, error) {
	n, err := s.bakery.CountCategory(ctx, nama)
	return n > 0, err
}

// ------------------------- PRODUK -------------------------

// ListProducts daftar produk; paket pilih varian ikut membawa daftar variannya.
func (s Service) ListProducts(ctx context.Context) ([]bakery.Product, error) {
	list, err := s.bakery.ListProducts(ctx)
	if err != nil {
		return nil, err
	}
	vars, err := s.bakery.ListProductVariants(ctx)
	if err != nil {
		return nil, err
	}
	idx := map[int64]int{}
	for i, p := range list {
		idx[p.ID] = i
	}
	for _, v := range vars {
		if i, ok := idx[v.ProductID]; ok {
			list[i].Variants = append(list[i].Variants, v)
		}
	}
	return list, nil
}

// AddProduct menambah produk lengkap dengan kategori, jenis, bobot, dan (untuk
// paket pilih varian) isi paket beserta variannya.
func (s Service) AddProduct(ctx context.Context, in bakery.ProductInput) (int64, error) {
	in.Nama = strings.TrimSpace(in.Nama)
	if in.Nama == "" || in.Harga < 0 {
		return 0, fmt.Errorf("%w: nama wajib diisi dan harga tidak boleh negatif", bakery.ErrValidation)
	}
	if in.Kategori == "" {
		in.Kategori = "Menu Hemat"
	}
	ok, err := s.categoryExists(ctx, in.Kategori)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: kategori %q belum ada", bakery.ErrValidation, in.Kategori)
	}
	jenis, err := normJenis(in.Jenis)
	if err != nil {
		return 0, err
	}
	isi, topping := isiPatokan, 1 // campuran tanpa rincian: 1 bertopping + sisanya tanpa topping
	if in.IsiBox != nil {
		isi = *in.IsiBox
	}
	if in.IsiTopping != nil {
		topping = *in.IsiTopping
	}
	isi, topping, err = normKomposisi(jenis, isi, topping)
	if err != nil {
		return 0, err
	}
	bobot := HitungBobot(jenis, isi, topping)
	if in.Bobot != nil {
		bobot = *in.Bobot
	}
	if err := checkBobot(bobot); err != nil {
		return 0, err
	}
	variants, err := NormVariants(in.MaksVarian, in.Variants)
	if err != nil {
		return 0, err
	}

	tx, err := s.bakery.BeginTx(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := s.bakery.InsertProduct(ctx, tx, in.Nama, in.Harga, in.Kategori, jenis, bobot, isi, topping, in.MaksVarian)
	if err != nil {
		return 0, err
	}
	if err := s.saveVariants(ctx, tx, id, in.MaksVarian, variants); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// PatchProduct mengubah sebagian kolom produk (PATCH /api/products/{id}).
func (s Service) PatchProduct(ctx context.Context, id int64, in bakery.ReqPatchProduct) error {
	if in.Nama == nil && in.Harga == nil && in.Aktif == nil && in.Kategori == nil && in.Jenis == nil && in.Bobot == nil &&
		in.IsiBox == nil && in.IsiTopping == nil && in.MaksVarian == nil && in.Variants == nil {
		return fmt.Errorf("%w: tidak ada yang diubah", bakery.ErrValidation)
	}
	// Cek penanda varian sebelum mengubah nama, harga, atau komposisi.
	if in.Variants != nil {
		if err := checkJenisVarian(*in.Variants); err != nil {
			return err
		}
	}
	if in.Nama != nil || in.Harga != nil || in.Aktif != nil {
		if err := s.UpdateProduct(ctx, id, in.Nama, in.Harga, in.Aktif); err != nil {
			return err
		}
	}
	if err := s.UpdateProductDetail(ctx, id, in); err != nil {
		return err
	}
	if in.MaksVarian != nil || in.Variants != nil {
		return s.UpdateProductVariants(ctx, id, in.MaksVarian, in.Variants)
	}
	return nil
}

// UpdateProductVariants mengubah isi paket dan/atau daftar varian. maks atau
// list yang nil berarti memakai nilai yang sudah tersimpan.
func (s Service) UpdateProductVariants(ctx context.Context, id int64, maks *int, list *[]bakery.VariantInput) error {
	tx, err := s.bakery.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := s.bakery.GetProductPrice(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return bakery.ErrNotFound
	}
	if err != nil {
		return err
	}
	m := p.MaksVarian
	if maks != nil {
		m = *maks
	}
	var in []bakery.VariantInput
	if list != nil {
		in = *list
	} else {
		cur, err := s.bakery.GetAllVariantsLock(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, v := range cur {
			aktif := v.Aktif
			in = append(in, bakery.VariantInput{ID: v.ID, Nama: v.Nama, OpsiLabel: v.OpsiLabel, OpsiPilihan: v.OpsiPilihan, Bertopping: v.Bertopping, Aktif: &aktif})
		}
	}
	variants, err := NormVariants(m, in)
	if err != nil {
		return err
	}
	if err := s.saveVariants(ctx, tx, id, m, variants); err != nil {
		return err
	}
	return tx.Commit()
}

// saveVariants menyamakan varian tersimpan dengan daftar baru (urutan = urutan daftar).
// Varian lama yang tidak ada di daftar dihapus; bila sudah pernah dipesan cukup
// dinonaktifkan supaya riwayat pesanan tetap utuh. Varian baru yang namanya sama
// dengan varian lama dipakai ulang (diaktifkan lagi) agar tidak bentrok nama.
func (s Service) saveVariants(ctx context.Context, tx *sqlx.Tx, productID int64, maks int, list []bakery.ProductVariant) error {
	cur, err := s.bakery.GetAllVariantsLock(ctx, tx, productID)
	if err != nil {
		return err
	}
	byID := map[int64]bakery.ProductVariant{}
	for _, v := range cur {
		byID[v.ID] = v
	}
	claimed := map[int64]bool{}
	for _, v := range list {
		if v.ID == 0 {
			continue
		}
		if _, ok := byID[v.ID]; !ok {
			return fmt.Errorf("%w: varian %d bukan milik produk ini", bakery.ErrValidation, v.ID)
		}
		claimed[v.ID] = true
	}
	for i := range list {
		if list[i].ID != 0 {
			continue
		}
		for _, old := range cur {
			if !claimed[old.ID] && strings.EqualFold(old.Nama, list[i].Nama) {
				list[i].ID = old.ID
				claimed[old.ID] = true
				break
			}
		}
	}
	for _, old := range cur {
		if claimed[old.ID] {
			continue
		}
		used, err := s.bakery.CountVariantUsage(ctx, tx, old.ID)
		if err != nil {
			return err
		}
		if used == 0 {
			err = s.bakery.DeleteProductVariant(ctx, tx, old.ID)
		} else if old.Aktif {
			old.Aktif = false
			err = s.bakery.UpdateProductVariant(ctx, tx, productID, old, 999)
		}
		if err != nil {
			return err
		}
	}
	for i, v := range list {
		if v.ID != 0 {
			err = s.bakery.UpdateProductVariant(ctx, tx, productID, v, i+1)
		} else {
			err = s.bakery.InsertProductVariant(ctx, tx, productID, v, i+1)
		}
		if err != nil {
			return err
		}
	}
	return s.bakery.UpdateProductMaksVarian(ctx, tx, productID, maks)
}

// UpdateProduct: ubah nama, harga, atau status aktif. Harga baru tidak
// mengubah order lama karena harga disalin ke order_items saat order dibuat.
func (s Service) UpdateProduct(ctx context.Context, id int64, nama *string, harga *float64, aktif *bool) error {
	if nama == nil && harga == nil && aktif == nil {
		return fmt.Errorf("%w: tidak ada yang diubah", bakery.ErrValidation)
	}
	if nama != nil && *nama == "" {
		return fmt.Errorf("%w: nama tidak boleh kosong", bakery.ErrValidation)
	}
	if harga != nil && *harga < 0 {
		return fmt.Errorf("%w: harga tidak boleh negatif", bakery.ErrValidation)
	}
	exists, err := s.bakery.CountProductByID(ctx, id)
	if err != nil {
		return err
	}
	if exists == 0 {
		return bakery.ErrNotFound
	}
	if nama != nil {
		if err := s.bakery.UpdateProductNama(ctx, id, *nama); err != nil {
			return err
		}
	}
	if harga != nil {
		if err := s.bakery.UpdateProductHarga(ctx, id, *harga); err != nil {
			return err
		}
	}
	if aktif != nil {
		if err := s.bakery.UpdateProductAktif(ctx, id, *aktif); err != nil {
			return err
		}
	}
	return nil
}

// UpdateProductDetail mengubah kategori, jenis, isi box, dan/atau bobot. Bila
// jenis atau isi box diganti tanpa bobot, bobot dihitung ulang dengan HitungBobot.
func (s Service) UpdateProductDetail(ctx context.Context, id int64, in bakery.ReqPatchProduct) error {
	if in.Kategori == nil && in.Jenis == nil && in.IsiBox == nil && in.IsiTopping == nil && in.Bobot == nil {
		return nil
	}
	jenis, isi, topping, err := s.bakery.GetProductKomposisi(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return bakery.ErrNotFound
	}
	if err != nil {
		return err
	}
	if in.Kategori != nil {
		ok, err := s.categoryExists(ctx, *in.Kategori)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: kategori %q belum ada", bakery.ErrValidation, *in.Kategori)
		}
		if err := s.bakery.UpdateProductKategori(ctx, id, *in.Kategori); err != nil {
			return err
		}
	}
	if in.Jenis != nil || in.IsiBox != nil || in.IsiTopping != nil {
		if in.Jenis != nil {
			j, err := normJenis(*in.Jenis)
			if err != nil {
				return err
			}
			if j == "campuran" && j != jenis && in.IsiTopping == nil {
				topping = 1
			}
			jenis = j
		}
		if in.IsiBox != nil {
			isi = *in.IsiBox
		}
		if in.IsiTopping != nil {
			topping = *in.IsiTopping
		}
		if isi, topping, err = normKomposisi(jenis, isi, topping); err != nil {
			return err
		}
		b := HitungBobot(jenis, isi, topping)
		if in.Bobot != nil {
			b = *in.Bobot
		}
		if err := checkBobot(b); err != nil {
			return err
		}
		return s.bakery.UpdateProductKomposisi(ctx, id, jenis, isi, topping, b)
	}
	if in.Bobot != nil {
		if err := checkBobot(*in.Bobot); err != nil {
			return err
		}
		return s.bakery.UpdateProductBobot(ctx, id, *in.Bobot)
	}
	return nil
}

// DeleteProduct hanya boleh untuk produk yang belum pernah dipesan; selain itu
// riwayat order akan rusak, jadi produk cukup dinonaktifkan.
func (s Service) DeleteProduct(ctx context.Context, id int64) error {
	used, err := s.bakery.CountProductUsage(ctx, id)
	if err != nil {
		return err
	}
	if used > 0 {
		return fmt.Errorf("%w: produk sudah pernah dipesan, nonaktifkan saja", bakery.ErrState)
	}
	n, err := s.bakery.DeleteProduct(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return bakery.ErrNotFound
	}
	return nil
}

// ------------------------- KATEGORI -------------------------

func (s Service) ListCategories(ctx context.Context) ([]string, error) {
	return s.bakery.ListCategories(ctx)
}

func (s Service) AddCategory(ctx context.Context, nama string) error {
	nama = strings.TrimSpace(nama)
	if nama == "" || len([]rune(nama)) > 60 {
		return fmt.Errorf("%w: nama kategori wajib diisi (maksimal 60 karakter)", bakery.ErrValidation)
	}
	ok, err := s.categoryExists(ctx, nama)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("%w: kategori %q sudah ada", bakery.ErrValidation, nama)
	}
	return s.bakery.InsertCategory(ctx, nama)
}

// DeleteCategory ditolak bila masih ada produk di kategori itu.
func (s Service) DeleteCategory(ctx context.Context, nama string) error {
	used, err := s.bakery.CountProductByCategory(ctx, nama)
	if err != nil {
		return err
	}
	if used > 0 {
		return fmt.Errorf("%w: kategori masih dipakai %d produk", bakery.ErrState, used)
	}
	n, err := s.bakery.DeleteCategory(ctx, nama)
	if err != nil {
		return err
	}
	if n == 0 {
		return bakery.ErrNotFound
	}
	return nil
}

// ------------------------- PELANGGAN -------------------------

func (s Service) ListCustomers(ctx context.Context) ([]bakery.Customer, error) {
	return s.bakery.ListCustomers(ctx)
}

// FindOrCreateCustomer memakai pelanggan yang sudah ada (nama + telepon sama)
// agar pembeli yang sama tidak tercatat berkali-kali; alamat diperbarui bila diisi.
func (s Service) FindOrCreateCustomer(ctx context.Context, nama, telepon, alamat string) (int64, error) {
	if nama == "" {
		return 0, fmt.Errorf("%w: nama pelanggan wajib diisi", bakery.ErrValidation)
	}
	id, err := s.bakery.FindCustomer(ctx, nama, telepon)
	if err == nil {
		if alamat != "" {
			if err := s.bakery.UpdateCustomerAlamat(ctx, id, alamat); err != nil {
				return 0, err
			}
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return s.bakery.InsertCustomer(ctx, nama, telepon, alamat)
}
