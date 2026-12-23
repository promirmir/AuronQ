// Run: node cmd/auronq-desktop/web_progress_test.cjs
const assert=require('node:assert/strict'), vm=require('node:vm');
const html=require('node:fs').readFileSync(__dirname+'/web/index.html','utf8');
const code=html.slice(html.indexOf('let startup=null'),html.indexOf('function toast(',html.indexOf('let startup=null')));
const elements={}, $=id=>elements[id]??={style:{},dataset:{}};
let t=0, response;
const ctx=vm.createContext({$,num:String,performance:{now:()=>t},lang:'pl',AbortController,setTimeout,clearTimeout,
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
 response={phase:'searching',node_running:true,peers:0,height:0};await poll();
 assert.equal($('nodePill').textContent,'No P2P contact');
 assert.equal($('nodeDot').className,'dot bad');
 response.peers=8;await poll();assert.equal($('statPeers').textContent,'0');
 response={phase:'connected',node_running:true,peers:4,recent:1,peer_age:1,peer_height:500,height:300};await poll();
 assert.equal($('replayBar').value,300);
 assert.match($('startupMetrics').textContent,/60%/);
 assert.equal($('statPeers').textContent,'1');
 response.peer_age=61;await poll();assert.equal($('nodeDot').className,'dot bad');
 response.peer_age=121;response.phase='searching';await poll();
 assert.equal($('replayBar').hidden,true);
 response={phase:'error',error:'test error'};await poll();
 assert.equal($('startupMessage').textContent,'test error');
})().catch(err=>{console.error(err);process.exitCode=1});

