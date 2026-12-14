import test from "node:test";
import assert from "node:assert/strict";
import { bebanPesanan, bobotItem, hitungBobot, toUiProduct } from "../utils/mapper.js";

const paket = toUiProduct({
    maks_varian: 2, bobot: 0.91,
    variants: [
        { id: 1, bertopping: true },
        { id: 2, bertopping: false },
        { id: 3, bertopping: true },
        { id: 4, bertopping: false, opsi_pilihan: ["Nanas"] },
        { id: 5, bertopping: null },
    ],
});
const pilih = (qty, ...ids) => ({ ...paket, qty, chosenVariants: ids.map(id => ({ id })) });

test("Pembagi campuran tetap 3 untuk berbagai isi box", () => {
    assert.equal(hitungBobot("Campuran", 2, 1), 0.74);
    assert.equal(hitungBobot("Campuran", 3, 1), 1.08);
    assert.equal(hitungBobot("Campuran", 4, 2), 1.49);
});

test("Pilihan varian menentukan bobot dan pembulatan dilakukan untuk seluruh pesanan", () => {
    assert.equal(bebanPesanan([pilih(100, 1, 2)]), 74);
    assert.equal(bebanPesanan([pilih(100, 1, 3)]), 82);
    assert.equal(bebanPesanan([pilih(2, 1, 2), pilih(3, 1, 3), { qty: 1, bobot: 1 }]), 5);
    const item = pilih(100, 2, 4);
    item.chosenVariants[1].opsi = "Nanas";
    assert.equal(bobotItem(item), 1);
});

test("Tidak memakai bobot lama ketika varian atau opsi belum valid", () => {
    for (const ids of [[1], [1, 1], [1, 4], [1, 5], [1, 99]]) {
        assert.equal(bebanPesanan([pilih(100, ...ids)]), null);
    }
});
