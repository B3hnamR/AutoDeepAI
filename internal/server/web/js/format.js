// Pure formatting functions: time / numbers / cost / magnitude compression / quota text.
//
// This group never touches the DOM or reads global state, takes strings or numbers, and returns
// displayable text, so it can be tested outside a browser (copy the bodies into node to run them).

export function fmtTime(s){
  if (!s) return "—";
  var d = new Date(s * 1000);
  var p = function(n){ return (n<10?"0":"")+n; };
  return d.getFullYear()+"-"+p(d.getMonth()+1)+"-"+p(d.getDate())+" "+p(d.getHours())+":"+p(d.getMinutes())+":"+p(d.getSeconds());
}
export function fmtNum(n){
  if (n === undefined || n === null) return "0";
  return Number(n).toLocaleString("en-US");
}
export function fmtCost(n){
  if (!n) return "$0";
  return "$" + Number(n).toFixed(6);
}
// fmtCompact compresses large numbers to K/M/B (3 significant digits), for columns like tokens / chars
// whose magnitude is huge and needs no digit-exact value. The exact value lives in the title and is
// visible on hover.
export function fmtCompact(n){
  var v = Number(n);
  // v is already a Number: use Number.isFinite rather than the global isFinite (which coerces and
  // would return true for strings like "12abc").
  if (!Number.isFinite(v)) return "0";
  var abs = Math.abs(v);
  if (abs < 1000) return String(v);
  var units = [[1e9,"B"],[1e6,"M"],[1e3,"K"]];
  for (var i = 0; i < units.length; i++){
    var d = units[i][0];
    if (abs < d) continue;
    var x = v / d;
    // 3 significant digits; on carry to 1000 step up a unit (999999 → 1M, not 1000K).
    if (i > 0 && Math.abs(Number(x.toPrecision(3))) >= 1000) {
      d = units[i-1][0];
      return Number((v / d).toPrecision(3)).toString() + units[i-1][1];
    }
    return Number(x.toPrecision(3)).toString() + units[i][1];
  }
  return String(v);
}
// fmtPercent formats a 0..1 ratio as a percentage; with known=false (no samples yet) it shows "—",
// matching the other empty columns and avoiding showing "no data" as 0.0% (which would suggest the
// cache never hits).
export function fmtPercent(ratio, known){
  if (!known || !Number.isFinite(ratio)) return "—";
  return (ratio * 100).toFixed(1) + "%";
}
export function theosText(al){
  if (!al) return "—";
  var v = al.balance || al.granted || "0";
  return v;
}

// perSecondText flattens the upstream "per-second billing" object into one readable line.
//
// The shape is a map (keys are billing tiers, values are theos per second). An empty object returns
// "—", matching the other empty columns; a single tier shows only the number to avoid noise like
// "standard: 0.5".
export function perSecondText(m) {
  const sec = m && m.theosPerSecond;
  if (!sec) return '—';
  const keys = Object.keys(sec);
  if (keys.length === 0) return '—';
  if (keys.length === 1) return String(sec[keys[0]]);
  return keys.map((k) => k + ': ' + sec[k]).join(' · ');
}
