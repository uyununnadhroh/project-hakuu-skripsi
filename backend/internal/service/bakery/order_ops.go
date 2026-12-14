package bakery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"bakery-scheduler/internal/entity/bakery"

	"github.com/jmoiron/sqlx"
)

// Transition mengubah status order: start, complete, cancel.
func (s Service) Transition(ctx context.Context, orderID int64, action, actor string) error {
	_, err := retryDeadlock(func() (struct{}, error) {
		return struct{}{}, s.transitionOnce(ctx, orderID, action, actor)
	})
	return err
}

func (s Service) transitionOnce(ctx context.Context, orderID int64, action, actor string) error {
	now := s.now()
	tx, err := s.bakery.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	status, err := s.bakery.GetOrderStatusLock(ctx, tx, orderID)
	if errors.Is(err, sql.ErrNoRows) {
		return bakery.ErrNotFound
	}
	if err != nil {
		return err
	}
	var to string
	switch action {
	case "start":
		if status != "terjadwal" && status != "at_risk" {
			return fmt.Errorf("%w: hanya order terjadwal yang bisa mulai diproduksi", bakery.ErrState)
		}
		// Produksi tidak boleh dimulai sebelum hari produksi yang dijadwalkan.
		pd, err := s.bakery.GetOrderProductionDay(ctx, tx, orderID)
		if err != nil {
			return err
		}
		if !pd.Valid || pd.String > fmtDay(DayOf(now)) {
			return fmt.Errorf("%w: produksi baru bisa dimulai pada hari produksi (%s)", bakery.ErrState, idDate(pd.String))
		}
		// Jam operasional produksi: mulai ProductionStartHour (06.00).
		set, err := s.loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		if now.Hour() < set.ProductionStartHour {
			return fmt.Errorf("%w: produksi baru bisa dimulai pukul %02d.00", bakery.ErrState, set.ProductionStartHour)
		}
		to = "diproduksi"
	case "complete":
		if status != "diproduksi" && status != "terlambat" {
			return fmt.Errorf("%w: order belum diproduksi", bakery.ErrState)
		}
		to = "selesai"
	case "cancel":
		if status == "selesai" || status == "batal" {
			return fmt.Errorf("%w: order sudah %s", bakery.ErrState, status)
		}
		to = "batal"
	default:
		return fmt.Errorf("%w: aksi tidak dikenal", bakery.ErrValidation)
	}
	if err := s.bakery.UpdateOrderStatus(ctx, tx, orderID, to); err != nil {
		return err
	}
	if to == "selesai" {
		if err := s.bakery.UpdateOrderDelivered(ctx, tx, orderID, now); err != nil {
			return err
		}
	}
	if to == "batal" { // lepaskan kapasitas dan tawaran yang masih menggantung
		if err := s.bakery.DeleteReservationsByOrder(ctx, tx, orderID); err != nil {
			return err
		}
		if err := s.bakery.ExpireOpenOffersByOrder(ctx, tx, orderID); err != nil {
			return err
		}
	}
	if err := s.audit(ctx, tx, orderID, actor, "status_"+to,
		map[string]string{"status": status}, map[string]string{"status": to}, ""); err != nil {
		return err
	}
	// Pembatalan dan pemajuan harus terlihat bersamaan saat daftar dimuat ulang.
	// Tulis audit batal dahulu agar penggeseran proaktif juga bisa dibalik.
	if to == "batal" {
		day, err := s.bakery.GetOrderProductionDay(ctx, tx, orderID)
		if err != nil {
			return err
		}
		if day.Valid && day.String >= fmtDay(now) {
			freed, err := s.parseDay(day.String)
			if err != nil {
				return err
			}
			set, err := s.loadSettings(ctx, tx)
			if err != nil {
				return err
			}
			if err := s.moveReservations(ctx, tx, now, set, fmtDay(AddDays(freed, 1))); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// RunHourly: lepas tahanan kedaluwarsa, hitung ulang skor, tandai terlambat,
// kunci jadwal hari berikutnya (frozen window) setelah jam produksi selesai.
func (s Service) RunHourly(ctx context.Context) error {
	now := s.now()
	tx, err := s.bakery.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	set, err := s.loadSettings(ctx, tx)
	if err != nil {
		return err
	}

	// 1. tahanan kedaluwarsa
	exps, err := s.bakery.GetExpiredOffers(ctx, tx, now)
	if err != nil {
		return err
	}
	for _, e := range exps {
		if err := s.bakery.DeleteReservation(ctx, tx, e.ResID); err != nil {
			return err
		}
		if err := s.bakery.UpdateOfferAnswered(ctx, tx, e.ID, "kedaluwarsa", now); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, e.OrderID, "sistem", "negosiasi_kedaluwarsa", nil, nil, "Batas waktu respons lewat"); err != nil {
			return err
		}
	}

	// 1b. order Baru yang sudah masuk jendela perencanaan menjadi Terjadwal
	win := now.Add(time.Duration(set.WindowHours * float64(time.Hour)))
	promote, err := s.bakery.GetNewOrdersInWindow(ctx, tx, win)
	if err != nil {
		return err
	}
	for _, id := range promote {
		if err := s.bakery.UpdateOrderStatus(ctx, tx, id, "terjadwal"); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, id, "sistem", "masuk_jendela", nil, nil, "Masuk jendela perencanaan 72 jam, status menjadi Terjadwal"); err != nil {
			return err
		}
	}

	// 2. tandai terlambat
	if err := s.bakery.MarkLateOrders(ctx, tx, now); err != nil {
		return err
	}

	// 3. hitung ulang skor
	rows, err := s.bakery.GetOrdersForRescore(ctx, tx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := s.bakery.UpdateOrderScore(ctx, tx, r.ID, ComputeScore(r.Input, now, set), now); err != nil {
			return err
		}
	}

	// 4. frozen window
	if now.Hour() >= set.ProductionEndHour {
		tomorrow := AddDays(DayOf(now), 1)
		if err := s.bakery.LockDaysUntil(ctx, tx, fmtDay(tomorrow)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.rebalance(ctx)
}

func (s Service) rebalance(ctx context.Context) error {
	_, err := retryDeadlock(func() (struct{}, error) { return struct{}{}, s.rebalanceOnce(ctx) })
	return err
}

// rebalanceOnce mempertahankan penggeseran proaktif H-1 ke H. Pesanan
// yang kembali ke H-1 tidak digeser lagi oleh job, tetapi tetap bisa
// dipindahkan WPS bila ada konflik nyata saat menerima pesanan baru.
func (s Service) rebalanceOnce(ctx context.Context) error {
	now := s.now()
	set, err := s.loadSettings(ctx, nil)
	if err != nil {
		return err
	}
	today := DayOf(now)
	if err := s.ensureDays(ctx, today, AddDays(today, 4), set); err != nil {
		return err
	}
	tx, err := s.bakery.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.moveReservations(ctx, tx, now, set, ""); err != nil {
		return err
	}

	// At risk
	if now.Hour() >= set.ProductionEndHour-set.WarnHours {
		risky, err := s.bakery.GetRiskOrders(ctx, tx, fmtDay(today))
		if err != nil {
			return err
		}
		for _, r := range risky {
			if err := s.bakery.UpdateOrderStatus(ctx, tx, r.ID, "at_risk"); err != nil {
				return err
			}
			if err := s.audit(ctx, tx, r.ID, "sistem", "at_risk", nil, nil, "Belum mulai diproduksi padahal jam produksi hari ini hampir selesai"); err != nil {
				return err
			}
			if err := s.notify(ctx, tx, r.ID, fmt.Sprintf("Order %s berisiko terlambat: belum mulai diproduksi.", r.Kode)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// moveReservations menjalankan kedua arah untuk job per jam. Saat ada
// pembatalan, advanceFrom membatasi pemajuan ke pesanan hari H yang
// H-1-nya baru dibebaskan, tanpa menggeser pesanan lain ke hari H.
func (s Service) moveReservations(ctx context.Context, tx *sqlx.Tx, now time.Time, set bakery.Settings, advanceFrom string) error {
	all, err := s.bakery.GetRebalanceItems(ctx, tx, fmtDay(now), advanceFrom)
	if err != nil {
		return err
	}
	type transfer struct {
		bakery.RebalanceItem
		target  time.Time
		advance bool
	}
	var items []transfer
	for _, it := range all {
		if it.Deadline, err = s.parseDay(it.DeadlineStr); err != nil {
			return err
		}
		if it.Cur, err = s.parseDay(it.CurStr); err != nil {
			return err
		}
		delivery := it.Deliver.In(s.loc)
		h := DayOf(delivery)
		prev := AddDays(h, -1)
		if !it.Deadline.Equal(h) || prev.Before(EarliestDay(delivery, now, set)) {
			continue
		}
		it.Score = ComputeScore(bakery.ScoreInput{Qty: it.Qty, DeliverAt: it.Deliver, OrderedAt: it.Order}, now, set).Total
		switch {
		case it.Cur.Equal(h):
			items = append(items, transfer{it, prev, true})
		case advanceFrom == "" && it.Cur.Equal(prev) && it.LastMove == "" && DeadlineDay(delivery, set).Equal(h):
			items = append(items, transfer{it, h, false})
		}
	}
	// Dahulukan pemajuan dengan skor tertinggi. Penggeseran proaktif
	// tetap memakai urutan skor terendah seperti sebelumnya.
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if !a.Deadline.Equal(b.Deadline) {
			return a.Deadline.Before(b.Deadline)
		}
		if a.advance != b.advance {
			return a.advance
		}
		if a.advance {
			return a.Score > b.Score
		}
		return a.Score < b.Score
	})

	var moved []transfer
	for _, it := range items {
		// Selalu kunci H-1 dahulu, termasuk ketika bergerak mundur dari H.
		prev, err := s.getDay(ctx, tx, AddDays(it.Deadline, -1), set, now)
		if err != nil {
			return err
		}
		h, err := s.getDay(ctx, tx, it.Deadline, set, now)
		if err != nil {
			return err
		}
		if prev.Locked || h.Locked {
			continue
		}
		if it.advance {
			if prev.Free() < it.Qty {
				continue
			}
			// Ruang yang dibuka oleh job itu sendiri bukan kapasitas baru.
			// Pembatalan juga bisa mengembalikan sisa ke angka semula.
			if !it.CanceledOnPreviousDay && (it.LegacyProactive ||
				(it.FreeAfterShift.Valid && int64(prev.Free()) <= it.FreeAfterShift.Int64)) {
				continue
			}
		} else if h.Free() < it.Qty {
			continue
		}
		if err := s.bakery.UpdateReservationDay(ctx, tx, it.ResID, fmtDay(it.target)); err != nil {
			return err
		}
		if err := s.bakery.UpdateOrderProductionDay(ctx, tx, it.OrderID, fmtDay(it.target)); err != nil {
			return err
		}
		moved = append(moved, it)
	}

	// Catat sisa setelah semua perpindahan, supaya dua pesanan dari
	// tanggal yang sama tidak saling memicu pemajuan pada jam berikutnya.
	for _, it := range moved {
		from, to := fmtDay(it.Cur), fmtDay(it.target)
		after := map[string]interface{}{"hari_produksi": to}
		action, reason := "dimajukan", "Kapasitas H-1 kembali mencukupi"
		if !it.advance {
			prev, err := s.getDay(ctx, tx, it.Cur, set, now)
			if err != nil {
				return err
			}
			after["sisa_h1"] = prev.Free()
			action, reason = "digeser", "Kapasitas hari kirim cukup, H-1 dilonggarkan untuk pesanan yang wajib H-1"
		}
		if err := s.audit(ctx, tx, it.OrderID, "sistem", action,
			map[string]string{"hari_produksi": from}, after, reason); err != nil {
			return err
		}
		if err := s.notify(ctx, tx, it.OrderID, fmt.Sprintf(
			"Order %s %s dari %s ke %s. %s.", it.Kode, action, from, to, reason)); err != nil {
			return err
		}
	}
	return nil
}
