const menu = document.querySelector('.menu');
const links = document.getElementById(menu.getAttribute('aria-controls'));
const setMenu = (open) => menu.setAttribute('aria-expanded', links.classList.toggle('open', open));
menu.addEventListener('click', () => setMenu(!links.classList.contains('open')));
// A link to a section of the same page would otherwise land under the open menu.
links.addEventListener('click', (event) => event.target.closest('a') && setMenu(false));

for (const button of document.querySelectorAll('.copy')) {
  const code = button.closest('.term').querySelector('code');
  if (!navigator.clipboard) continue;
  button.hidden = false;
  button.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(Array.from(code.children, (line) => line.textContent).join('\n'));
      button.textContent = 'Copied';
    } catch {
      getSelection().selectAllChildren(code);
      button.textContent = 'Press Ctrl+C';
    }
    setTimeout(() => (button.textContent = 'Copy'), 2000);
  });
}
