async (selectors) => {
  // Two frames, so the last paint and its layout shifts are recorded.
  await new Promise((resolve) => {
    setTimeout(resolve, 500);
    requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(resolve, 50)));
  });
  const entries = (type) =>
    new Promise((resolve) => {
      const found = [];
      try {
        const observer = new PerformanceObserver((list) => found.push(...list.getEntries()));
        observer.observe({ type, buffered: true });
        setTimeout(() => {
          found.push(...observer.takeRecords());
          observer.disconnect();
          resolve(found);
        }, 100);
      } catch {
        resolve(found);
      }
    });
  const [paints, largest, shifts] = await Promise.all([
    entries('paint'),
    entries('largest-contentful-paint'),
    entries('layout-shift'),
  ]);
  // CLS: the worst burst of shifts, each within 1 s of the last and at most 5 s long.
  let cls = 0;
  let burst = 0;
  let first = 0;
  let last = 0;
  for (const shift of shifts) {
    if (shift.hadRecentInput) continue;
    if (burst && shift.startTime - last < 1000 && shift.startTime - first < 5000) {
      burst += shift.value;
    } else {
      burst = shift.value;
      first = shift.startTime;
    }
    last = shift.startTime;
    cls = Math.max(cls, burst);
  }
  const elements = {};
  for (const selector of selectors) {
    try {
      elements[selector] = !!document.querySelector(selector);
    } catch {
      elements[selector] = false;
    }
  }
  const navigation = performance.getEntriesByType('navigation')[0];
  const paint = paints.find((entry) => entry.name === 'first-contentful-paint');
  return {
    title: document.title.slice(0, 1000),
    text: document.body ? document.body.innerText.slice(0, 1000000) : '',
    elements,
    loadMs: navigation ? navigation.loadEventEnd || navigation.loadEventStart || 0 : 0,
    ttfbMs: navigation && navigation.responseStart > 0 ? navigation.responseStart : null,
    fcpMs: paint ? paint.startTime : null,
    lcpMs: largest.length ? largest[largest.length - 1].startTime : null,
    cls: paint ? cls : null,
  };
}
