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

// Pages returns a whole MP4 even on byte-range requests. A segmented VOD
// lets a chapter start immediately without fetching the earlier chapters.
const loading = cinema.querySelector('.film-loading');
let player;
let library;
let playback;

function loadLibrary() {
  if (!library) {
    library = new Promise((resolve, reject) => {
      const script = document.createElement('script');
      script.src = 'media/stream/hls-1.7.5.min.js';
      script.onload = () => resolve(window.Hls);
      script.onerror = () => { library = undefined; reject(new Error('HLS')); };
      document.head.append(script);
    });
  }
  return library;
}

function resetMedia() {
  player?.destroy();
  player = undefined;
  film.pause();
  film.removeAttribute('src');
  film.load();
}

function startMovie(run) {
  if (run.signal.aborted || !cinema.open) return;
  film.play().catch(error => {
    if (run.signal.aborted || error.name === 'AbortError') return;
    loading.hidden = true;
    if (error.name !== 'NotAllowedError') failed.hidden = false;
  });
}

async function openFilm(link) {
  const start = Number(link.dataset.start);
  const tall = vertical.matches;
  const src = tall ? 'media/controlhub-mobile.mp4' : 'media/controlhub.mp4';
  const manifest = 'media/stream/' + (tall ? 'tall' : 'wide') + '/index.m3u8';
  const run = new AbortController();
  playback = run;
  returnTo = link;
  failed.hidden = true;
  loading.hidden = false;
  direct.href = link.href;
  cinema.classList.toggle('tall', tall);
  cinema.showModal();
  updatePreview();
  film.poster = tall ? 'media/poster-mobile.webp' : 'media/poster.webp';
  const signal = run.signal;
  film.addEventListener('playing', () => { loading.hidden = true; }, { once: true, signal });
  const useSegments = location.protocol !== 'file:' && !location.hostname.endsWith('.github.io');
  let fallback = false;
  async function playFile() {
    if (signal.aborted || fallback) return;
    fallback = true;
    resetMedia();
    let target = src;
    if (useSegments) {
      try {
        const res = await fetch(src, { signal, headers: { Range: 'bytes=0-0' } });
        if (res.status === 200 && res.headers.get('Content-Type')?.startsWith('video/')) {
          const data = await res.blob();
          if (signal.aborted) return;
          target = URL.createObjectURL(data);
          signal.addEventListener('abort', () => URL.revokeObjectURL(target), { once: true });
        }
      } catch { /* Retry using the native player below. */ }
    }
    if (signal.aborted) return;
    film.src = target;
    film.currentTime = start;
    startMovie(run);
  }
  film.addEventListener('error', () => {
    if (signal.aborted || !cinema.open) return;
    if (!fallback) { playFile(); return; }
    loading.hidden = true;
    failed.hidden = false;
  }, { signal });
  if (!useSegments) return playFile();
  if (!window.MediaSource && film.canPlayType('application/vnd.apple.mpegurl')) {
    film.src = manifest;
    film.currentTime = start;
    startMovie(run);
    return;
  }
  const Hls = await loadLibrary().catch(() => null);
  if (signal.aborted) return;
  if (!Hls?.isSupported()) return playFile();
  player = new Hls({ startPosition: start, startLevel: 0, maxBufferLength: 8, maxMaxBufferLength: 12, backBufferLength: 10 });
  // A cached first fragment can overstate bandwidth. Allow an HD upgrade
  // only after the current playback position has four seconds in reserve.
  player.on(Hls.Events.FRAG_BUFFERED, () => {
    if (!player || player.autoLevelCapping !== 0) return;
    const ranges = film.buffered;
    for (let i = 0; i < ranges.length; i++) {
      if (ranges.start(i) <= film.currentTime + 0.1 && ranges.end(i) - film.currentTime >= 4) {
        player.autoLevelCapping = -1;
        break;
      }
    }
  });
  player.on(Hls.Events.ERROR, (_, data) => { if (data.fatal) playFile(); });
  player.on(Hls.Events.MANIFEST_PARSED, () => {
    player.autoLevelCapping = 0;
    startMovie(run);
  });
  player.loadSource(manifest);
  player.attachMedia(film);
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
document.getElementById('close').addEventListener('click', () => cinema.close());
cinema.addEventListener('click', event => {
  if (event.target !== cinema) return;
  const box = cinema.getBoundingClientRect();
  if (event.clientY < box.top || event.clientY > box.bottom || event.clientX < box.left || event.clientX > box.right) cinema.close();
});
cinema.addEventListener('close', () => {
  playback?.abort();
  resetMedia();
  loading.hidden = true;
  selectFormat();
  returnTo?.focus({ preventScroll: true });
  updatePreview();
});
