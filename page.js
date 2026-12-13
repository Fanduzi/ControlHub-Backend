'use strict';

const hero = document.getElementById('loop');
const motion = document.getElementById('motion');
const cinema = document.getElementById('cinema');
const film = document.getElementById('film');
const direct = document.getElementById('direct');
const failed = document.getElementById('failed');
const reduced = matchMedia('(prefers-reduced-motion: reduce)');
const small = matchMedia('(max-width: 790px)');
const vertical = matchMedia('(max-aspect-ratio: 4/5)');
let heroVisible = true;
let userPaused = false;
let returnTo;

function motionLabel() {
  const label = hero.paused ? '播放动画' : '暂停动画';
  motion.title = label;
  motion.setAttribute('aria-label', label);
  motion.classList.toggle('paused', hero.paused);
}

function updatePreview() {
  const still = reduced.matches || small.matches || navigator.connection?.saveData;
  motion.hidden = !!still || !!hero.error;
  if (still || !heroVisible || document.hidden || userPaused || cinema.open || hero.error) {
    hero.pause();
    return;
  }
  if (!hero.hasAttribute('src')) hero.src = 'media/hero.mp4';
  hero.play().catch(motionLabel);
}
hero.muted = true;
hero.addEventListener('playing', motionLabel);
hero.addEventListener('pause', motionLabel);
hero.addEventListener('error', () => { motion.hidden = true; });
motion.addEventListener('click', () => {
  userPaused = !hero.paused;
  updatePreview();
});
reduced.addEventListener('change', updatePreview);
small.addEventListener('change', updatePreview);
document.addEventListener('visibilitychange', updatePreview);
if ('IntersectionObserver' in window) {
  new IntersectionObserver(([entry]) => {
    heroVisible = entry.isIntersecting;
    updatePreview();
  }).observe(hero);
}
motionLabel();
updatePreview();

function selectFormat() {
  if (cinema.open) return;
  const src = vertical.matches ? 'media/controlhub-mobile.mp4' : 'media/controlhub.mp4';
  for (const link of document.querySelectorAll('[data-start]')) {
    link.href = src + (Number(link.dataset.start) ? '#t=' + link.dataset.start : '');
  }
}
vertical.addEventListener('change', selectFormat);
selectFormat();

// Keep captions clear of the impact controls and the masked result column.
for (const track of film.querySelectorAll('track')) {
  track.addEventListener('load', () => {
    if (!cinema.classList.contains('tall')) return;
    for (const cue of Array.from(track.track.cues || [])) {
      if (cue.startTime >= 8.89 && cue.startTime < 20) {
        cue.snapToLines = false;
        cue.line = 16.05;
      } else if (cue.startTime >= 26 && cue.startTime < 28.5) {
        cue.snapToLines = false;
        cue.line = 83;
      }
    }
  });
}

function openFilm(link) {
  const start = Number(link.dataset.start);
  const tall = vertical.matches;
  const src = tall ? 'media/controlhub-mobile.mp4' : 'media/controlhub.mp4';
  returnTo = link;
  failed.hidden = true;
  direct.href = link.href;
  cinema.classList.toggle('tall', tall);
  cinema.showModal();
  updatePreview();
  film.poster = tall ? 'media/poster-mobile.webp' : 'media/poster.webp';
  if (film.getAttribute('src') !== src || film.error) film.src = src;
  film.currentTime = start;
  film.play().catch(error => {
    if (cinema.open && error.name !== 'AbortError' && error.name !== 'NotAllowedError') {
      failed.hidden = false;
    }
  });
}
if (typeof cinema.showModal === 'function') {
  for (const link of document.querySelectorAll('[data-start]')) {
    link.addEventListener('click', event => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      openFilm(link);
    });
  }
}
film.addEventListener('error', () => { if (cinema.open) failed.hidden = false; });
document.getElementById('close').addEventListener('click', () => cinema.close());
cinema.addEventListener('click', event => {
  if (event.target !== cinema) return;
  const box = cinema.getBoundingClientRect();
  if (event.clientY < box.top || event.clientY > box.bottom || event.clientX < box.left || event.clientX > box.right) cinema.close();
});
cinema.addEventListener('close', () => {
  film.pause();
  selectFormat();
  returnTo?.focus({ preventScroll: true });
  updatePreview();
});
