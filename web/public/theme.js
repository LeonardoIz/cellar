// Runs before the first paint, as an external file because the CSP forbids inline scripts. Keep the key in step with src/theme.tsx.
try {
  var theme = localStorage.getItem("cellar-theme");
  if (theme === "light" || theme === "dark") document.documentElement.dataset.theme = theme;
} catch (e) {
  // Storage denied: follow the system theme.
}
