// Run: node cmd/auronq-desktop/web_progress_test.cjs
const assert=require('node:assert/strict'), vm=require('node:vm');
const html=require('node:fs').readFileSync(__dirname+'/web/index.html','utf8');
const code=html.slice(html.indexOf('let startup=null'),html.indexOf('function toast(',html.indexOf('let startup=null')));
const elements={}, $=id=>elements[id]??={style:{},dataset:{}};
let t=0, response;
const ctx=vm.createContext({$,performance:{now:()=>t},lang:'pl',AbortController,setTimeout,clearTimeout,
  fetch:async()=>({ok:!!response,json:async()=>response})});
vm.runInContext(code,ctx);
(async()=>{
 const poll=()=>ctx.refreshStartup();
 const p={step:'read',done:3,total:10,idle:0,elapsed:1};
 response={phase:'preparing',replay:p};
 await poll();
 assert.equal($('replayBar').value,3);
 assert.match($('startupMetrics').textContent,/30%/);
 p.step='verify';p.idle=30;
 await poll();
 assert.match($('startupTitle').textContent,/odpowiada/);
 assert.match($('startupMessage').textContent,/UTXO/);
 t=6000;response=null;await poll();
 assert.match($('startupTitle').textContent,/Brak odpowiedzi/);
 assert.equal($('replayBar').hidden,true);
 ctx.lang='en';response={phase:'preparing',replay:{...p,step:'save',total:0,idle:0}};
 await poll();
 assert.match($('startupMessage').textContent,/Saving/);
 assert.equal($('replayBar').hidden,true);
 response={phase:'error',error:'test error'};await poll();
 assert.equal($('startupMessage').textContent,'test error');
})().catch(err=>{console.error(err);process.exitCode=1});

