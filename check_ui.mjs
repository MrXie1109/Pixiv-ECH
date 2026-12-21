import { spawn } from 'node:child_process';
const [chrome, url] = process.argv.slice(2);
const port = 9400 + Math.floor(Math.random()*300);
const c = spawn(chrome, ['--headless=new','--disable-gpu','--no-first-run','--remote-debugging-port='+port,'--remote-allow-origins=*','about:blank'], {stdio:'ignore'});
const sleep = ms => new Promise(r=>setTimeout(r,ms));
let targets=null;
for (let i=0;i<60;i++){try{const r=await fetch('http://127.0.0.1:'+port+'/json'); targets=await r.json(); if(targets.some(t=>t.type==='page')) break;}catch{} await sleep(400);}
const page=targets&&targets.find(t=>t.type==='page');
const ws=new WebSocket(page.webSocketDebuggerUrl);
let id=0; const pending=new Map(); let errs=[];
ws.onmessage=ev=>{const m=JSON.parse(ev.data); if(m.id&&pending.has(m.id)){pending.get(m.id)(m);pending.delete(m.id);} else if(m.method==='Runtime.exceptionThrown'){errs.push(m.params.exceptionDetails.text+' '+JSON.stringify(m.params.exceptionDetails.exception?.description||'').slice(0,400));} else if(m.method==='Runtime.consoleAPICalled'&&m.params.type==='error'){errs.push('CONSOLE '+m.params.args.map(a=>a.value||a.description||'').join(' ').slice(0,300));}};
await new Promise(res=>ws.onopen=res);
function send(method,params={}){return new Promise(res=>{const i=++id; pending.set(i,res); ws.send(JSON.stringify({id:i,method,params}));});}
await send('Runtime.enable'); await send('Page.enable');
await send('Page.navigate',{url});
await sleep(12000);
const ev=await send('Runtime.evaluate',{expression:`JSON.stringify({cards:document.querySelectorAll('.card').length,sk:document.querySelectorAll('.skeleton').length,info:document.getElementById('rankInfo').textContent,head:document.body.innerText.slice(0,200)})`,returnByValue:true});
console.log('EVAL',ev.result?.result?.value);
console.log('ERRORS',errs.slice(0,10));
c.kill(); process.exit(0);
