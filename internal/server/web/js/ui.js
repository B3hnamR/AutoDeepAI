// Lightweight toast notification.

import { $ } from './dom.js';

export function toast(msg, kind){
  var el = $("#toast");
  if (!el) return;
  el.textContent = msg;
  el.className = "toast show " + (kind||"");
  el.title = "Click to dismiss";
  el.onclick = function(){
    clearTimeout(toast._t);
    el.className = "toast";
  };
  clearTimeout(toast._t);
  var dur = kind === "err" ? 6500 : 4200;
  toast._t = setTimeout(function(){ el.className = "toast"; }, dur);
}
