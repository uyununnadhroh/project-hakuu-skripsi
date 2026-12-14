package bakery

import (
	"context"
	"testing"
	"time"
)

func (e *env) runHours(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		*e.now = e.now.Add(time.Hour)
		if err := e.svc.RunHourly(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *env) checkSchedule(t *testing.T, id int64, day string, advances int) {
	t.Helper()
	var production, reservation string
	var count, audits, messages int
	err := e.db.QueryRow(`SELECT DATE_FORMAT(o.hari_produksi,'%Y-%m-%d'),
		DATE_FORMAT(MIN(r.tanggal),'%Y-%m-%d'),COUNT(*)
		FROM orders o JOIN capacity_reservations r ON r.order_id=o.id
		WHERE o.id=? AND r.tipe='tetap' GROUP BY o.hari_produksi`, id).Scan(&production, &reservation, &count)
	if err != nil {
		t.Fatal(err)
	}
	if production != day || reservation != day || count != 1 {
		t.Errorf("order %d: produksi %s, reservasi %s (%d), ingin satu di %s", id, production, reservation, count, day)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE order_id=? AND aksi='dimajukan'`, id).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE order_id=? AND pesan LIKE '%dimajukan%'`, id).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if audits != advances || messages != advances {
		t.Errorf("order %d: audit %d, notifikasi %d, ingin %d pemajuan", id, audits, messages, advances)
	}
}

func TestRebalanceAfterCancellation(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		morning, flexible        int
		proactive, flexibleFirst bool
	}{
		{"langsung di H", 350, 100, false, false},
		{"digeser proaktif", 100, 100, true, false},
		{"digeser WPS", 300, 200, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, 400, 0)
			var morning, flexible int64
			if tc.flexibleFirst {
				flexible = e.order(t, tc.flexible, at(14, 11, 0)).OrderID
				morning = e.order(t, tc.morning, at(14, 9, 0)).OrderID
			} else {
				morning = e.order(t, tc.morning, at(14, 9, 0)).OrderID
				flexible = e.order(t, tc.flexible, at(14, 11, 0)).OrderID
			}
			if tc.proactive {
				e.checkSchedule(t, flexible, "2026-10-13", 0)
			}
			e.runHours(t, 2)
			e.checkSchedule(t, flexible, "2026-10-14", 0)
			e.checkSchedule(t, morning, "2026-10-13", 0)
			if err := e.svc.Transition(context.Background(), morning, "cancel", "penjual"); err != nil {
				t.Fatal(err)
			}
			// Periksa segera setelah API batal selesai, tanpa menunggu job per jam.
			e.checkSchedule(t, flexible, "2026-10-13", 1)
			e.runHours(t, 2)
			e.checkSchedule(t, flexible, "2026-10-13", 1)
			if e.used(t, "2026-10-13") != tc.flexible || e.used(t, "2026-10-14") != 0 {
				t.Fatal("beban reservasi salah")
			}
		})
	}
}

func TestRebalanceLockedDays(t *testing.T) {
	for _, day := range []string{"2026-10-13", "2026-10-14"} {
		t.Run(day, func(t *testing.T) {
			e := setup(t, 400, 0)
			morning := e.order(t, 350, at(14, 9, 0))
			flex := e.order(t, 100, at(14, 15, 0))
			if _, err := e.db.Exec(`UPDATE daily_capacity SET terkunci=1 WHERE tanggal=?`, day); err != nil {
				t.Fatal(err)
			}
			if err := e.svc.Transition(context.Background(), morning.OrderID, "cancel", "penjual"); err != nil {
				t.Fatal(err)
			}
			e.checkSchedule(t, flex.OrderID, "2026-10-14", 0)
			e.runHours(t, 2)
			e.checkSchedule(t, flex.OrderID, "2026-10-14", 0)
		})
	}
}

func TestConflictCannotMoveIntoLockedDay(t *testing.T) {
	e := setup(t, 400, 0)
	flex := e.order(t, 300, at(14, 15, 0))
	if _, err := e.db.Exec(`UPDATE daily_capacity SET terkunci=1 WHERE tanggal='2026-10-14'`); err != nil {
		t.Fatal(err)
	}
	incoming := e.order(t, 200, at(14, 9, 0))
	if len(incoming.Moved) != 0 {
		t.Fatal("WPS memindahkan pesanan ke hari terkunci")
	}
	e.checkSchedule(t, flex.OrderID, "2026-10-13", 0)
}

func TestRebalanceSharedCapacity(t *testing.T) {
	e := setup(t, 400, 0)
	// H-1 tersisa 50. Setelah 100 dibatalkan hanya satu pesanan muat.
	e.order(t, 250, at(14, 8, 0))
	cancel := e.order(t, 100, at(14, 9, 0))
	later := e.order(t, 100, at(14, 16, 0))
	earlier := e.order(t, 100, at(14, 11, 0))
	if err := e.svc.Transition(context.Background(), cancel.OrderID, "cancel", "penjual"); err != nil {
		t.Fatal(err)
	}
	e.runHours(t, 3)
	e.checkSchedule(t, earlier.OrderID, "2026-10-13", 1)
	e.checkSchedule(t, later.OrderID, "2026-10-14", 0)
	if e.used(t, "2026-10-13") != 350 || e.used(t, "2026-10-14") != 100 {
		t.Fatal("kapasitas dihitung dua kali")
	}
}

func TestRebalanceProactiveBatch(t *testing.T) {
	e := setup(t, 400, 0)
	a := e.order(t, 100, at(18, 12, 0))
	b := e.order(t, 120, at(18, 16, 0))
	e.runHours(t, 3)
	e.checkSchedule(t, a.OrderID, "2026-10-18", 0)
	e.checkSchedule(t, b.OrderID, "2026-10-18", 0)
	// Ada pesanan masuk lalu batal, sisa H-1 kembali sama dengan sesudah penggeseran.
	morning := e.order(t, 150, at(18, 9, 0))
	if err := e.svc.Transition(context.Background(), morning.OrderID, "cancel", "penjual"); err != nil {
		t.Fatal(err)
	}
	e.runHours(t, 3)
	e.checkSchedule(t, a.OrderID, "2026-10-17", 1)
	e.checkSchedule(t, b.OrderID, "2026-10-17", 1)
	if d, err := e.svc.GetOrder(context.Background(), a.OrderID); err != nil || d.Status != "baru" {
		t.Fatalf("status di luar jendela berubah: %+v, %v", d, err)
	}
}

func TestRebalanceBeforeAndAfterUpgrade(t *testing.T) {
	e := setup(t, 400, 0)
	morning := e.order(t, 100, at(14, 9, 0))
	flex := e.order(t, 100, at(14, 15, 0))
	e.runHours(t, 1)
	if _, err := e.db.Exec(`UPDATE audit_log SET data_sesudah=JSON_OBJECT('hari_produksi','2026-10-14'),
		alasan='Jam kirim >= jam siap dan kapasitas hari kirim cukup; H-1 dilonggarkan untuk pesanan yang wajib H-1'
		WHERE order_id=? AND aksi='digeser'`, flex.OrderID); err != nil {
		t.Fatal(err)
	}
	e.runHours(t, 1)
	e.checkSchedule(t, flex.OrderID, "2026-10-14", 0)
	if err := e.svc.Transition(context.Background(), morning.OrderID, "cancel", "penjual"); err != nil {
		t.Fatal(err)
	}
	e.runHours(t, 2)
	e.checkSchedule(t, flex.OrderID, "2026-10-13", 1)
}

func TestRebalanceCapacityIncrease(t *testing.T) {
	e := setup(t, 400, 0)
	flex := e.order(t, 100, at(14, 15, 0))
	e.runHours(t, 2)
	e.checkSchedule(t, flex.OrderID, "2026-10-14", 0)
	if err := e.svc.UpdateSettings(context.Background(), map[string]float64{"kapasitas_harian": 500}); err != nil {
		t.Fatal(err)
	}
	e.runHours(t, 2)
	e.checkSchedule(t, flex.OrderID, "2026-10-13", 1)
}

func TestCancelRestoresWPSImmediately(t *testing.T) {
	e := setup(t, 800, 0)
	ctx := context.Background()
	// Ada 500 box yang wajib H-1. Pesanan sore 200 box masih muat.
	e.order(t, 300, at(15, 8, 0))
	e.order(t, 200, at(15, 9, 0))
	flex := e.order(t, 200, at(15, 15, 0))
	e.checkSchedule(t, flex.OrderID, "2026-10-14", 0)
	trigger := e.order(t, 250, at(15, 10, 0))
	if len(trigger.Moved) != 1 || trigger.Moved[0].OrderID != flex.OrderID {
		t.Fatalf("pesanan sore harus digeser WPS: %+v", trigger)
	}
	e.checkSchedule(t, flex.OrderID, "2026-10-15", 0)
	other := e.order(t, 100, at(18, 14, 0))
	if err := e.svc.Transition(ctx, trigger.OrderID, "cancel", "penjual"); err != nil {
		t.Fatal(err)
	}
	e.checkSchedule(t, flex.OrderID, "2026-10-14", 1)
	e.checkSchedule(t, other.OrderID, "2026-10-17", 0)
	if e.used(t, "2026-10-14") != 700 || e.used(t, "2026-10-15") != 0 {
		t.Errorf("setelah batal: H-1=%d, H=%d", e.used(t, "2026-10-14"), e.used(t, "2026-10-15"))
	}
	e.runHours(t, 2)
	e.checkSchedule(t, flex.OrderID, "2026-10-14", 1)
}
