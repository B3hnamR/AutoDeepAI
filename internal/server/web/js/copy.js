// Console copy helpers.
//
// The console ships in English only, so there is no translation table: t() just fills
// {placeholder} values into a template. Every user-visible message still goes through t() so
// dynamic copy stays one greppable template instead of string concatenation scattered across
// modules (console_copy_test.go ratchets that).

// t fills {name} placeholders in a copy template.
//
// Missing keys are left in place rather than replaced with "undefined": a half-typed template is
// easier to spot on screen than a silently swallowed message.
export function t(s, vars) {
  if (!vars) return s;
  return String(s).replace(/\{(\w+)\}/g, function (m, k) {
    return Object.prototype.hasOwnProperty.call(vars, k) ? String(vars[k]) : m;
  });
}
