(function () {
  var STORAGE_KEY = 'ff-theme';
  var root = document.documentElement;
  var mq = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)');

  function currentTheme() {
    var explicit = root.dataset.mode || root.dataset.theme;
    if (explicit === 'dark' || explicit === 'light') return explicit;
    return mq && mq.matches ? 'dark' : 'light';
  }

  function applyTheme(mode) {
    root.dataset.mode = mode;
    root.dataset.theme = mode;
  }

  function syncButton(btn) {
    var dark = currentTheme() === 'dark';
    btn.textContent = dark ? 'Light' : 'Dark';
    btn.setAttribute('aria-pressed', String(dark));
    btn.setAttribute('aria-label', dark ? 'Switch to light mode' : 'Switch to dark mode');
  }

  function init() {
    var btn = document.querySelector('.theme-toggle');
    if (!btn) return;
    syncButton(btn);
    btn.addEventListener('click', function () {
      var next = currentTheme() === 'dark' ? 'light' : 'dark';
      applyTheme(next);
      try { localStorage.setItem(STORAGE_KEY, next); } catch (e) {}
      syncButton(btn);
    });
    if (mq && mq.addEventListener) {
      mq.addEventListener('change', function () {
        if (!root.dataset.mode && !root.dataset.theme) syncButton(btn);
      });
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();
