(function () {
  "use strict";
  if (window.__INLINE_CHAT_LOADING__) return;
  window.__INLINE_CHAT_LOADING__ = true;

  var API_HOST = "__API_HOST__";
  var WIDGET_URL = API_HOST + "/widget.js";

  var loadScript = function (src) {
    return new Promise(function (resolve, reject) {
      if (document.querySelector('script[src="' + src + '"]')) return resolve();
      var s = document.createElement("script");
      s.src = src;
      s.defer = true;
      s.onload = resolve;
      s.onerror = reject;
      document.head.appendChild(s);
    });
  };

  fetch(API_HOST + "/api/version", { cache: "no-store" })
    .then(function (r) {
      return r.ok ? r.json() : null;
    })
    .then(function (d) {
      return d && d.version ? WIDGET_URL + "?v=" + encodeURIComponent(d.version) : WIDGET_URL;
    })
    .catch(function () {
      return WIDGET_URL;
    })
    .then(loadScript)
    .catch(function (err) {
      window.__INLINE_CHAT_LOADING__ = false;
      console.error("Chat Widget Load Error:", err);
    });
})();
