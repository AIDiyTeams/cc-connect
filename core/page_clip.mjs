// Loaded from the bridge, with the same deployment-managed Playwright runtime
// as competitor monitoring and the same outbound checks as the public reader.
import {launchVisualBrowser} from './visual-browser.mjs';
import {startPublicEgressProxy} from './public-egress-proxy.mjs';
import {readFileSync} from 'node:fs';

function locate(quote) {
  const norm = s => s.normalize('NFKC').toLowerCase().replace(/[^\p{L}\p{N}]/gu,'');
  const needle = norm(quote);
  if (needle.length < 12 || !document.body) return null;
  // Identify a contiguous visible passage even across adjacent cells. Prefer
  // a full row, and use a DOM range for long wrappers instead of clipping them.
  const visible = n => n instanceof HTMLElement && n.getClientRects().length &&
    !n.closest('nav,header,footer,dialog,form,[hidden],[aria-hidden=true]') &&
    getComputedStyle(n).visibility === 'visible';
  let node = document.body;
  if (!norm(node.innerText).includes(needle)) return null;
  for (let i=0; i<48; i++) {
    const child = Array.from(node.children).find(c => visible(c) && norm(c.innerText).includes(needle));
    if (!child) break;
    node = child;
  }
  if (!visible(node)) return null;
  const row = node.closest('tr,[role=row]');
  if (row) node = row;
  else if (node.offsetWidth<360 && node.parentElement?.offsetHeight<400) node=node.parentElement;
  let target=node;
  if (node.offsetHeight>570) {
    const walker=document.createTreeWalker(node,NodeFilter.SHOW_TEXT);
    let text='', parts=[];
    for(let t=walker.nextNode();t;t=walker.nextNode()) {
      if(!visible(t.parentElement)) continue;
      const s=norm(t.data);
      if(!s) continue;
      parts.push({t,start:text.length,end:text.length+s.length});
      text+=s;
      if(text.length>1500000) return null;
    }
    const pos=text.indexOf(needle);
    if(pos<0) return null;
    const from=parts.find(p=>p.end>pos), to=parts.find(p=>p.end>=pos+needle.length);
    target=document.createRange();
    target.setStart(from.t,0);
    target.setEnd(to.t,to.t.length);
    from.t.parentElement.scrollIntoView({block:'center',behavior:'instant'});
  } else node.scrollIntoView({block:'center',inline:'center',behavior:'instant'});
  const r=target.getBoundingClientRect();
  if (r.width<80 || r.height<12 || r.height>640 || r.left < -1 || r.right>innerWidth+1) return null;
  if (r.top<0 || r.bottom>innerHeight) return null;
  for (const y of [r.top+5, r.top+r.height/2, r.bottom-5]) {
    const mid=document.elementFromPoint(r.left+r.width/2,y);
    if(!mid || !node.contains(mid) || mid.closest('[aria-modal=true],dialog')) return null;
  }
  // Show the whole viewport. Mark only a compact, unambiguous piece of evidence.
  const left=Math.max(2,Math.floor(r.left)-7), top=Math.max(2,Math.floor(r.top)-6);
  return {left,top,width:Math.min(innerWidth-2,Math.ceil(r.right)+7)-left,
    height:Math.min(innerHeight-2,Math.ceil(r.bottom)+6)-top,
    mark:r.height<innerHeight*.42 && node!==document.body && (row!=null ||
      norm(node.innerText).length<=needle.length*4 || target!==node)};
}

function highlight(box) {
  const marker=document.createElement('div');
  marker.setAttribute('aria-hidden','true');
  marker.style.cssText='all:initial;display:block;position:fixed;pointer-events:none;z-index:2147483647;'+
    'box-sizing:border-box;border:3px solid #e22a34;border-radius:7px;box-shadow:0 0 0 1px #fff9;'+
    `left:${box.left}px;top:${box.top}px;width:${box.width}px;height:${box.height}px`;
  document.documentElement.appendChild(marker);
  return marker;
}

async function capture({url,quote}) {
  const proxy=await startPublicEgressProxy();
  let runtime;
  try {
    runtime=await launchVisualBrowser(undefined,{proxy:proxy.proxy,timeout:12000});
    const context=await runtime.browser.newContext({viewport:{width:1280,height:840},
      locale:'en-US',serviceWorkers:'block',acceptDownloads:false,deviceScaleFactor:1});
    const page=await context.newPage();
    await context.route('**/*',r=>['media'].includes(r.request().resourceType())?r.abort():r.continue());
    const response=await page.goto(url,{waitUntil:'domcontentloaded',timeout:16000});
    if(!response?.ok()) throw Error('navigation');
    const location=page.url();
    const origin=new URL(url), current=new URL(location);
    if (origin.protocol!==current.protocol || origin.host.replace(/^www\./,'')!==current.host.replace(/^www\./,'')
        || current.search || current.username || current.password) return;
    const deadline=Date.now()+11500;
    while(Date.now()<deadline && page.url()===location){
      const clip=await page.evaluate(locate,quote);
      await new Promise(r=>setTimeout(r,350));
      if(!clip || JSON.stringify(clip)!==JSON.stringify(await page.evaluate(locate,quote))) continue;
      const marker=clip.mark ? await page.evaluateHandle(highlight,clip) : null;
      let bytes;
      try {
        bytes=await page.screenshot({type:'jpeg',quality:90,animations:'disabled',timeout:6000});
      } finally {
        if(marker) {
          await marker.evaluate(el=>el.remove());
          await marker.dispose();
        }
      }
      if (bytes.length>=1500 && bytes.length<=1500000 && page.url()===location &&
        JSON.stringify(clip)===JSON.stringify(await page.evaluate(locate,quote))) return bytes;
    }
  } finally {
    try { await runtime?.close(); } finally { await proxy.close(); }
  }
}
try {
  const bytes=await capture(JSON.parse(readFileSync(0,'utf8')));
  if(bytes) process.stdout.write(bytes);
  else process.exitCode=3;
} catch { process.exitCode=4; }
