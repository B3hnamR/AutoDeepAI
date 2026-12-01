// Shared state and pure helpers for table-header sorting.
//
// accounts uses server-side paging, so sorting must be pushed to the backend; the other small tables
// hold little data and can be sorted on the front end.

export const sortState = {
  accounts: { key: "", desc: false },
  models:   { key: "", desc: false },
  keys:     { key: "", desc: false },
  logs:     { key: "", desc: false }
};

export function markSort(tableSel, st){
  document.querySelectorAll(tableSel + " th[data-sort]").forEach(function(th){
    var on = th.getAttribute("data-sort") === st.key;
    th.classList.toggle("asc", on && !st.desc);
    th.classList.toggle("desc", on && st.desc);
    // Screen readers only honour aria-sort, they cannot see the class.
    if (on) th.setAttribute("aria-sort", st.desc ? "descending" : "ascending");
    else th.removeAttribute("aria-sort");
  });
}

export function toggleSort(name, key){
  var st = sortState[name];
  if (st.key === key) st.desc = !st.desc;
  else { st.key = key; st.desc = false; }
  return st;
}

export function cmpVal(a, b){
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

export function sortCopy(list, st, getters){
  var g = getters[st.key];
  if (!g || !st.key) return list.slice();
  return list.slice().sort(function(x, y){
    var c = cmpVal(g(x), g(y));
    return st.desc ? -c : c;
  });
}
