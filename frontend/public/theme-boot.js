// Pre-boot theme application to avoid a flash-of-wrong-theme before the JS
// bundle loads. A file, not inline, because the CSP is script-src 'self'.
// Mirrors theme.ts — keep the id list in sync.
(function () {
  try {
    var t = localStorage.getItem('theme');
    var ok = ['light', 'dark', 'midnight', 'sepia', 'contrast'];
    document.documentElement.dataset.theme = ok.indexOf(t) >= 0 ? t : 'light';
  } catch (e) {
    document.documentElement.dataset.theme = 'light';
  }
})();
