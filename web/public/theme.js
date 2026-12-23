// Runs before the first paint, so a chosen theme never flashes the other one.
var theme = localStorage.getItem('theme')
if (theme === 'light' || theme === 'dark') document.documentElement.dataset.theme = theme
