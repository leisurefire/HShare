package main

// indexHTML is the single-page web UI (vanilla JS, no external assets).
const indexHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>HONOR Share · honshare</title>
<style>
  :root{--bg:#0f1216;--card:#171c23;--line:#2a323d;--fg:#e6edf3;--mut:#8b98a5;--acc:#3b82f6;--ok:#22c55e;--err:#ef4444;--warn:#f59e0b}
  *{box-sizing:border-box}
  body{margin:0;font:14px/1.5 "Segoe UI",system-ui,"Microsoft YaHei",sans-serif;background:var(--bg);color:var(--fg)}
  header{display:flex;align-items:center;gap:16px;padding:14px 22px;border-bottom:1px solid var(--line);background:#11151b}
  header h1{font-size:17px;margin:0;font-weight:600}
  header .me{color:var(--mut);font-size:12px}
  header .me b{color:var(--fg)}
  main{display:grid;grid-template-columns:320px 1fr;gap:16px;padding:18px 22px;max-width:1280px;margin:0 auto}
  @media(max-width:900px){main{grid-template-columns:1fr}}
  section{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:14px}
  h2{font-size:13px;text-transform:uppercase;letter-spacing:.06em;color:var(--mut);margin:0 0 10px}
  .dev{display:flex;align-items:center;gap:10px;padding:9px 10px;border:1px solid var(--line);border-radius:8px;margin-bottom:8px;cursor:pointer;transition:.15s}
  .dev:hover{border-color:var(--acc)}
  .dev.sel{border-color:var(--acc);background:#13233d}
  .dev .ic{width:30px;height:30px;border-radius:7px;background:#233044;display:grid;place-items:center;font-size:15px}
  .dev .nm{font-weight:600}
  .dev .sub{color:var(--mut);font-size:11px;font-family:Consolas,monospace}
  .drop{border:1.5px dashed var(--line);border-radius:8px;padding:22px;text-align:center;color:var(--mut);cursor:pointer;margin-bottom:10px}
  .drop.over{border-color:var(--acc);color:var(--fg);background:#13233d}
  textarea,input[type=text]{width:100%;background:#0d1117;border:1px solid var(--line);border-radius:8px;color:var(--fg);padding:8px 10px;font:inherit;resize:vertical}
  .row{display:flex;gap:8px;align-items:center;margin-top:10px}
  button{background:var(--acc);border:0;color:#fff;border-radius:8px;padding:8px 14px;font:inherit;cursor:pointer}
  button.ghost{background:transparent;border:1px solid var(--line);color:var(--fg)}
  button.ok{background:var(--ok)} button.err{background:var(--err)}
  button:disabled{opacity:.45;cursor:not-allowed}
  .task{border:1px solid var(--line);border-radius:8px;padding:10px 12px;margin-bottom:8px}
  .task .top{display:flex;justify-content:space-between;gap:10px}
  .task .name{font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .task .st{font-size:12px;color:var(--mut)}
  .bar{height:5px;border-radius:3px;background:#0d1117;margin-top:8px;overflow:hidden}
  .bar > i{display:block;height:100%;background:var(--acc);width:0;transition:width .2s}
  .incoming{border:1px solid var(--warn);border-radius:8px;padding:12px;margin-bottom:10px;background:#2a2213}
  .incoming .title{font-weight:600;margin-bottom:6px}
  .files{color:var(--mut);font-size:12px;max-height:90px;overflow:auto;margin:6px 0}
  .log{font-family:Consolas,monospace;font-size:12px;color:var(--mut);max-height:160px;overflow:auto;margin-top:10px;white-space:pre-wrap}
  .pill{display:inline-block;padding:1px 8px;border-radius:99px;font-size:11px;background:#233044}
</style>
</head>
<body>
<header>
  <h1>◆ HONOR Share</h1>
  <div class="me">本机：<b id="me">…</b> <span id="meSub"></span></div>
</header>
<main>
  <div>
    <section>
      <h2>附近设备</h2>
      <div id="devices"></div>
      <div class="row"><button class="ghost" onclick="refresh()">刷新</button><span id="devCount" class="pill"></span></div>
    </section>
    <section style="margin-top:16px">
      <h2>接收中</h2>
      <div id="pending"></div>
      <div id="pendingEmpty" style="color:var(--mut)">暂无待确认的接收</div>
    </section>
  </div>
  <div>
    <section>
      <h2>发送</h2>
      <div id="drop" class="drop" onclick="document.getElementById('fileInput').click()">
        拖放文件或文件夹，或点击选择文件<br><small>每个文件夹会自动打包为一个 ZIP</small>
      </div>
      <input id="fileInput" type="file" multiple style="display:none">
      <input id="folderInput" type="file" webkitdirectory multiple style="display:none">
      <button class="ghost" onclick="document.getElementById('folderInput').click()">选择文件夹</button>
      <div id="fileList" class="files"></div>
      <div class="row">
        <button id="sendBtn" onclick="sendFiles()" disabled>发送文件</button>
        <button class="ghost" onclick="sendText()">发送文本</button>
      </div>
      <textarea id="text" rows="2" placeholder="文本内容（点击“发送文本”）" style="margin-top:10px"></textarea>
    </section>
    <section style="margin-top:16px">
      <h2>传输任务</h2>
      <div id="tasks"><div style="color:var(--mut)">暂无任务</div></div>
      <div class="log" id="log"></div>
    </section>
  </div>
</main>
<script>
let selected=null, files=[], info=null;
const $=id=>document.getElementById(id);
const esc=s=>String(s??'').replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
const fmt=n=>n>1e9?(n/1e9).toFixed(2)+' GB':n>1e6?(n/1e6).toFixed(1)+' MB':n>1e3?(n/1e3).toFixed(0)+' KB':n+' B';
async function j(u,body){const o=body?{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)}:{};const r=await fetch(u,o);const t=await r.text();if(!r.ok)throw new Error(t||r.status);return t?JSON.parse(t):null;}
function log(m){const el=$('log');el.textContent='['+new Date().toLocaleTimeString()+'] '+m+'\n'+el.textContent;}
async function loadInfo(){info=await j('/api/info');$('me').textContent=info.info.nickname;const ble=info.ble&&info.ble.enabled?' · BLE['+(info.ble.backend_used||info.ble.backend||'winrt')+'/'+(info.ble.stack||'dual')+']('+info.ble.ble_summary+')':'';$('meSub').textContent=''+info.info.summary.slice(0,12)+'…'+ble+' · 保存到 '+info.config.receiveDir;}
async function refresh(){const ds=await j('/api/devices');const el=$('devices');$('devCount').textContent=ds.length+' 台';el.innerHTML=ds.length?'':'<div style="color:var(--mut)">未发现设备，正在 BLE/LAN 扫描…</div>';for(const d of ds){const div=document.createElement('div');div.className='dev'+(selected===d.summary?' sel':'');const sub=d.bleAddr?('BLE '+esc(d.bleAddr)+(d.rssi?' · '+d.rssi+'dBm':'')+(d.isHuawei?' · Huawei':'')):(esc(d.ip||'')+':'+d.port+' · '+esc(d.summary.slice(0,12))+'…');div.innerHTML='<div class="ic">'+(d.deviceType===3?'💻':d.deviceType===5?'📱':'📱')+'</div><div><div class="nm">'+esc(d.nickname)+'</div><div class="sub">'+sub+'</div></div>';div.onclick=()=>{selected=d.summary;refresh();updSend();};el.appendChild(div);}}
function updSend(){$('sendBtn').disabled=!(selected&&files.length);}
function selectFiles(items){
  files=items;
  const groups=new Map();
  for(const {path,file} of files){
    const name=path.split('/')[0]+(path.includes('/')?'.zip':'');
    groups.set(name,(groups.get(name)||0)+(file?.size||0));
  }
  $('fileList').innerHTML=[...groups].map(([name,size])=>'• '+esc(name)+' <span style="color:var(--mut)">('+fmt(size)+' 原始大小)</span>').join('<br>');
  updSend();
}
$('fileInput').onchange=$('folderInput').onchange=e=>{
  selectFiles([...e.target.files].map(file=>({path:file.webkitRelativePath||file.name,file})));
  e.target.value='';
};
async function collect(entry,items){
  const path=entry.fullPath.slice(1);
  if(entry.isFile){
    items.push({path,file:await new Promise((ok,fail)=>entry.file(ok,fail))});
    return;
  }
  items.push({path:path+'/'});
  const reader=entry.createReader();
  for(;;){
    const batch=await new Promise((ok,fail)=>reader.readEntries(ok,fail));
    if(!batch.length)return;
    for(const child of batch)await collect(child,items);
  }
}
const drop=$('drop');drop.ondragover=e=>{e.preventDefault();drop.classList.add('over');};drop.ondragleave=()=>drop.classList.remove('over');
drop.ondrop=async e=>{
  e.preventDefault();drop.classList.remove('over');
  const roots=[...e.dataTransfer.items].filter(i=>i.kind==='file').map(i=>i.webkitGetAsEntry?.());
  if(!roots.length||roots.some(r=>!r)){
    selectFiles([...e.dataTransfer.files].map(file=>({path:file.name,file})));
    return;
  }
  selectFiles([]);
  try{
    const items=[];
    for(const root of roots)await collect(root,items);
    selectFiles(items);
  }catch(err){log('读取文件夹失败: '+err.message);}
};
async function sendText(){const t=$('text').value;if(!selected||!t){alert('请选择设备并输入文本');return;}try{await j('/api/send',{device:selected,text:t});log('已发起文本发送');$('text').value='';}catch(e){log('发送失败: '+e.message);}}
async function sendFiles(){if(!selected||!files.length)return;try{const fd=new FormData();fd.append('device',selected);fd.append('entries',JSON.stringify(files.map(f=>f.path)));for(const {file} of files)if(file)fd.append('files',file,file.name);const r=await fetch('/api/sendupload',{method:'POST',body:fd});const t=await r.text();if(!r.ok)throw new Error(t||r.status);log('文件发送完成');}catch(e){log('发送失败: '+e.message);}}
async function loadTasks(){const ts=await j('/api/tasks');const el=$('tasks');if(!ts.length){el.innerHTML='<div style="color:var(--mut)">暂无任务</div>';return;}el.innerHTML=ts.slice().reverse().map(t=>{const pct=t.bytes?Math.min(100,Math.round(t.done/t.bytes*100)):(t.state==='done'?100:0);const cls=t.state==='error'?'err':t.state==='done'?'ok':t.state==='rejected'?'err':'';return '<div class="task"><div class="top"><div class="name">'+(t.direction==='send'?'⬆ ':'⬇ ')+esc(t.files.join(', ')||t.kind)+'</div><div class="st">'+ (t.direction==='send'?'→ ':'← ') + esc(t.peerName) + ' · <span class="pill">'+esc(t.state)+'</span></div></div><div class="bar"><i style="width:'+pct+'%;background:'+(t.state==='error'?'var(--err)':t.state==='done'?'var(--ok)':'var(--acc)')+'"></i></div><div class="st" style="margin-top:4px">'+fmt(t.done)+' / '+fmt(t.bytes)+' · '+pct+'%'+(t.error?' · <span style="color:var(--err)">'+esc(t.error)+'</span>':'')+'</div></div>';}).join('');}
async function loadPending(){const ps=await j('/api/pending');const el=$('pending');$('pendingEmpty').style.display=ps.length?'none':'block';el.innerHTML='';for(const p of ps){const div=document.createElement('div');div.className='incoming';div.innerHTML='<div class="title">'+esc(p.peer.nickname)+' 想发送'+esc(p.meta.kind==='text'?'文本':'文件')+'</div><div class="files">'+(p.meta.kind==='text'?esc((p.meta.text&&p.meta.text.text)||''):p.meta.files.map(f=>esc(f.task_fileName)+' ('+fmt(f.task_fileSize)+')').join('<br>'))+'</div><div class="row"><button class="ok" onclick="decide(\''+p.id+'\',true)">接收</button><button class="err" onclick="decide(\''+p.id+'\',false)">拒绝</button></div>';el.appendChild(div);}}
async function decide(id,a){try{await j('/api/decide',{id,accept:a});log(a?'已接受 '+id:'已拒绝 '+id);loadPending();}catch(e){log('操作失败: '+e.message);}}
function sse(){const es=new EventSource('/api/events');['device_found','device_lost','incoming','accept','reject','progress','done','error','text'].forEach(k=>es.addEventListener(k,e=>{try{const ev=JSON.parse(e.data);if(k==='done')log((ev.message||'完成')+' '+(ev.summary||''));if(k==='error')log('错误: '+ev.message);if(k==='text')log('收到文本: '+ev.message);if(k==='incoming')log('来自 '+(ev.data?.peer?.nickname||'')+' 的接收请求');}catch(_){}
  if(k==='device_found'||k==='device_lost')refresh();if(k==='incoming'||k==='accept'||k==='reject')loadPending();if(k==='progress'||k==='done'||k==='error'||k==='accept')loadTasks();}));}
(async()=>{await loadInfo();await refresh();await loadTasks();await loadPending();sse();setInterval(refresh,3000);setInterval(loadTasks,500);setInterval(loadPending,1500);})();
</script>
</body>
</html>
`
