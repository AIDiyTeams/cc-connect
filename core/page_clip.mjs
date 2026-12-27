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
  const mid=document.elementFromPoint(r.left+r.width/2,r.top+r.height/2);
  if(!mid || !node.contains(mid) || mid.closest('[aria-modal=true],dialog')) return null;
  const x=Math.max(0,Math.floor(r.left)-16), y=Math.max(0,Math.floor(r.top+scrollY)-(row?6:55));
  return {x,y,width:Math.min(innerWidth-x,Math.ceil(r.width)+32),
    height:Math.min(document.documentElement.scrollHeight-y,Math.ceil(r.height)+(row?12:110))};
}

async function capture({url,quote}) {
  const proxy=await startPublicEgressProxy();
  let runtime;
  try {
    runtime=await launchVisualBrowser(undefined,{proxy:proxy.proxy,timeout:12000});
    const context=await runtime.browser.newContext({viewport:{width:1440,height:1000},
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
      const bytes=await page.screenshot({clip,fullPage:true,type:'jpeg',quality:90,animations:'disabled',timeout:6000});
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
