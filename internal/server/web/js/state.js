// Shared mutable UI state for the console.
//
// Only a few fields "multiple modules need to read and write": the account pager cursor, page size
// and mask toggle. Account data itself is not here — it is paginated by the server and passed to
// the renderer as an argument.

export const ui = { acctPage: 0, acctPageSize: 20, mask: false };

// Pagination preference is remembered in localStorage; only whitelisted values are accepted so a
// hand-edited bad value cannot empty the list.
try {
  const ps = parseInt(localStorage.getItem('autodeepai_acct_page_size'), 10);
  if (ps === 20 || ps === 50 || ps === 100) ui.acctPageSize = ps;
} catch { /* use the default when localStorage is unavailable */ }

// Same for the mask toggle: true only when explicitly remembered as enabled (off by default so it
// does not hurt out-of-the-box readability).
try {
  ui.mask = localStorage.getItem('autodeepai_acct_mask') === '1';
} catch { /* keep the default when localStorage is unavailable */ }
