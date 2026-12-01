// Accounts pager widget: Prev / Next / per-page count.
//
// Kept apart from rendering: the pager only "changes ui.acctPage / acctPageSize and then asks app.js
// to re-fetch", it does not build query strings itself. The total and page label are handled by
// updateAcctPager in render/accounts.js, so "N pages total" is not computed in two places.

import { $ } from './dom.js';
import { ui } from './state.js';

const SIZE_KEY = "autodeepai_acct_page_size";

// initAccountPager binds the pager controls.
//
// onChange is called after the page or page size changes (app.js passes loadAccounts and also syncs
// the hash).
export function initAccountPager(onChange) {
  var notify = onChange || function () {};

  $("#acctSize").value = String(ui.acctPageSize);

  $("#acctPrev").onclick = function () {
    if (ui.acctPage <= 0) return;
    ui.acctPage--;
    notify();
  };

  $("#acctNext").onclick = function () {
    ui.acctPage++;
    notify();
  };

  $("#acctSize").onchange = function () {
    var v = parseInt(this.value, 10);
    if (v !== 20 && v !== 50 && v !== 100) return;
    ui.acctPageSize = v;
    ui.acctPage = 0;
    try { localStorage.setItem(SIZE_KEY, String(v)); } catch { /* ignore in private mode */ }
    notify();
  };
}
