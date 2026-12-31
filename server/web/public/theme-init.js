// Applies the saved theme before first paint to avoid a light/dark flash.
// Kept as an external file (not inline) so a strict CSP with script-src 'self' still allows it.
(function () {
  try {
    var pref = localStorage.getItem('inote.theme') || 'system';
    var prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
    var theme = pref === 'dark' || (pref !== 'light' && prefersDark) ? 'dark' : 'light';
    document.documentElement.dataset.theme = theme;
    document.documentElement.dataset.themePref = pref;
  } catch (e) {
    document.documentElement.dataset.theme = 'light';
    document.documentElement.dataset.themePref = 'system';
  }
})();
