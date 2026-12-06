/* Set the theme before first paint (loaded synchronously from <head>), so a
   dark-mode operator does not get a white flash. Its own file, not inline,
   so the Content-Security-Policy can forbid inline script outright. */
(function () {
  try {
    var c = localStorage.getItem('p4wnp1.theme') || 'auto';
    var dark = c === 'dark' || (c === 'auto' &&
      window.matchMedia('(prefers-color-scheme: dark)').matches);
    document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
  } catch (e) {
    document.documentElement.setAttribute('data-theme', 'light');
  }
})();
