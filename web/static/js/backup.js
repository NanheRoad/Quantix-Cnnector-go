export function setupBackup(api) {
  const get = id => document.getElementById(id);
  const post = (path, body) => api(`/api/config/${path}`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: typeof body === 'string' ? body : JSON.stringify(body),
  });
  const scopes = [...get('backup-scopes').querySelectorAll('input')];
  const selection = () => Object.fromEntries(scopes.map(input => [input.value, input.checked]));
  const download = get('backup-download');
  const apply = get('restore-apply');
  const file = get('restore-file');
  const mode = get('restore-mode');
  const list = get('restore-list');
  const summary = get('restore-summary');
  const fields = {code:'工位代码', name:'名称', device_category:'设备分类', protocol_template:'关联协议', connection_params:'连接参数', template_variables:'模板变量', poll_interval:'轮询间隔', enabled:'启用状态', template:'协议内容', description:'描述', protocol_type:'协议类型', is_system:'内置标记', agent_api_key:'打印密钥', server_url:'服务器地址', client_id:'客户端 ID', default_printer_name:'默认打印机', bartender_executable:'BarTender 路径', job_type:'任务类型', max_concurrent_jobs:'并发数', long_poll_ms:'长轮询时间', poll_interval_ms:'轮询间隔', max_job_age_minutes:'任务有效期', missing_created_at_policy:'缺失时间策略', skip_jobs_before_startup:'跳过启动前任务'};
  for (const btn of document.querySelectorAll('#backup-panel [data-close]')) btn.onclick = () => btn.closest('dialog').close();
  function updateScope() {
    const scope = selection();
    const protocols = scopes.find(input => input.value === 'protocol_templates');
    protocols.disabled = scope.devices;
    if (scope.devices) protocols.checked = true;
    get('backup-files').disabled = !scope.template_mappings;
    if (!scope.template_mappings) get('backup-files').checked = false;
    download.disabled = !scopes.some(input => input.checked);
    get('backup-note').textContent = (scope.devices ? '导出设备会同时导出协议模板。' : '') + (scope.secrets ? '文件含明文密钥，请妥善保管。' : '已排除系统密钥和常见密码字段。分享前请检查自定义参数。');
  }
  get('backup-scopes').onchange = updateScope;
  get('backup-open').onclick = () => {
    get('backup-error').textContent = '';
    updateScope();
    get('backup-dialog').showModal();
  };
  download.onclick = async () => {
    download.disabled = true;
    try {
      const response = await api('/api/config/export', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({...selection(),files:get("backup-files").checked})}, true);
      const data = JSON.parse(response);
      const link = document.createElement('a');
      const stamp = new Date().toLocaleString('sv-SE').replace(/\D/g, '');
      link.download = `Quantix-Connector_${data.workstation?.code || 'local'}_${stamp}.json`;
      link.href = URL.createObjectURL(new Blob([response], { type: 'application/json' }));
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 30000);
      get('backup-dialog').close();
    } catch (err) { get('backup-error').textContent = err.message; }
    finally { updateScope(); }
  };

  let remap = {ports:{}, printer:''};
  const resetPreview = () => { remap = {ports:{}, printer:''}; get('restore-probe').checked=false; preview(); };
  function showOptions(checks, data) {
    const root = get('restore-options');
    root.replaceChildren();
    get('restore-checks').textContent = checks.warnings.join(' · ');
    function choice(label, current, choices, selected, set) {
      const wrapper=document.createElement('label');
      wrapper.textContent=label;
      const select=document.createElement('select');
      select.add(new Option(`保留原值 ${current || ''}`,''));
      for (const name of new Set([...(choices || []),selected])) if(name && name!==current) select.add(new Option(name,name));
      select.value=selected || '';
      select.onchange=()=>{ set(select.value); preview(); };
      wrapper.append(select);
      root.append(wrapper);
    }
    for (const d of data.devices || []) {
      if(Object.hasOwn(checks.serial,d.device_code)) choice(`${d.name} · 串口`,d.connection_params.port,checks.ports,remap.ports[d.device_code],v=>remap.ports[d.device_code]=v);
    }
    if(data.print_agent && (checks.printers?.length || data.print_agent.default_printer_name)) choice('默认打印机',data.print_agent.default_printer_name,checks.printers,remap.printer,v=>remap.printer=v);
  }
  function downloadBlob(blob,name) {
    const a=document.createElement('a');a.href=URL.createObjectURL(blob);a.download=name;a.click();setTimeout(()=>URL.revokeObjectURL(a.href),30000);
  }
  const historyDialog=get('history-dialog');
  const historyStatus=get('history-status');
  function renderHistory(files) {
    const root=get('history-list');root.replaceChildren();
    if(!files.length) root.textContent='暂无备份';
    for (const name of files) {
      const row=document.createElement('div');row.className='row';
      row.textContent=name.replace(/^config_(....)(..)(..)_(..)(..)(..).*$/,'$1-$2-$3 $4:$5:$6');
      for(const action of ['下载','对比与恢复']) {
        const btn=document.createElement('button');btn.textContent=action;
        btn.onclick=async()=>{
          try {
            const blob=await api(`/api/config/history/${name}`,{},'blob');
            if(action==='下载') return downloadBlob(blob,name);
            historyDialog.close();get('restore-open').click();
            const dt=new DataTransfer();dt.items.add(new File([blob],name));file.files=dt.files;mode.value='replace';resetPreview();
          } catch(e){historyStatus.textContent=e.message;}
        };row.append(btn);
      }
      root.append(row);
    }
  }
  get('history-open').onclick=async()=>{
    historyDialog.showModal();historyStatus.textContent='正在读取…';
    try {const {files,policy}=await api('/api/config/history');get('history-change').checked=policy.changes;get('history-hours').value=policy.hours;renderHistory(files);historyStatus.textContent='';}catch(e){historyStatus.textContent=e.message;}
  };
  get('history-save').onclick=async()=>{
    try {await api('/api/config/policy',{method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify({changes:get('history-change').checked,hours:Number(get('history-hours').value)})});historyStatus.textContent='策略已保存';}catch(e){historyStatus.textContent=e.message;}
  };
  get('history-create').onclick=async()=>{
    try {renderHistory((await post('history',{})).files);historyStatus.textContent='已创建备份';}catch(e){historyStatus.textContent=e.message;}
  };
  get('batch-open').onclick=()=>get('batch-dialog').showModal();
  get('batch-download').onclick=async()=>{
    try {
      const stations=get('batch-codes').value.trim().split(/\r?\n/).map(line=>{const [code,...parts]=line.split(/[,，]/);return {code:code.trim(),name:parts.join(',').trim()};});
      const scope={devices:true,protocol_templates:true,print_agent:true,template_mappings:true};
      downloadBlob(await api('/api/config/batch',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({stations,scope})},'blob'),'Quantix-Workstations.zip');get('batch-dialog').close();
    } catch(e){get('batch-error').textContent=e.message;}
  };
  let request, generation = 0;
  async function preview() {
    const current = ++generation;
    request = null;
    apply.disabled = true;
    list.hidden = true;
    get('restore-options').replaceChildren();get('restore-checks').textContent='';
    summary.textContent = get('restore-error').textContent = '';
    get('restore-note').classList.toggle('warning', mode.value === 'replace');
    get('restore-note').textContent = {
      merge: '同编码设备和同名协议将更新，保留本机独有的配置。',
      add: '跳过已有设备、协议和映射，保留已有工位和密钥。',
      replace: '将删除文件所含范围内本机独有的设备、自定义协议和映射。请核对删除项。',
    }[mode.value];
    const selected = file.files[0];
    if (!selected) return;
    try {
      if (selected.size > 32 * 1024 * 1024) throw new Error('配置文件超过 32 MB');
      const raw = (await selected.text()).replace(/^\uFEFF/, '');
      const data = JSON.parse(raw);
      if (current !== generation) return;
      // Preserve large integers in device and protocol parameters across the browser round trip.
      const payload = revision => `{"file":${raw},"probe":${get('restore-probe').checked},"ports":${JSON.stringify(remap.ports)},"printer":${JSON.stringify(remap.printer)},"mode":${JSON.stringify(mode.value)},"revision":${JSON.stringify(revision)}}`;
      const {revision, changes, checks, values} = await post('import/preview', payload(''));
      if (current !== generation) return;
      showOptions(checks,data);
      const tbody = list.querySelector('tbody');
      tbody.replaceChildren();
      const counts = new Map();
      for (const [index,item] of changes.entries()) {
        counts.set(item.action, (counts.get(item.action) || 0) + 1);
        const tr = tbody.insertRow();
        if (item.action === '删除') tr.className = 'removed';
        const labels = [...new Set([...item.fields.split('、'), ...Object.keys(values[index] || {})])].filter(Boolean).map(k => (fields[k] || (k==='path'?'路径':k)) + (values[index]?.[k] ? ` ${values[index][k]}` : '')).join('\n');
        for (const text of [item.kind, item.name, item.action, labels || '—']) tr.insertCell().textContent = text;
      }
      summary.textContent = [data.workstation?.code, data.exported_at && new Date(data.exported_at).toLocaleString(), ...[...counts].map(([k,v]) => `${k} ${v} 项`)].filter(Boolean).join(' · ') || '没有可导入的变更';
      list.hidden = !changes.length;
      request = {body:payload(revision), key:data.api_key};
      apply.disabled = !changes.some(item => ['新增','更新','删除'].includes(item.action));
    } catch (err) {
      if (current === generation) get('restore-error').textContent = err instanceof SyntaxError ? '请使用有效的 JSON 文件' : err.message;
    }
  }
  file.onchange = resetPreview; get('restore-probe').onchange = mode.onchange = preview;
  const dialog = get('restore-dialog');
  get('restore-open').onclick = () => { file.value = ''; mode.value = 'merge'; resetPreview(); dialog.showModal(); };
  dialog.onclose = () => { generation++; request = null; file.value = ''; };
  dialog.oncancel = event => { if (file.disabled) event.preventDefault(); };
  apply.onclick = async () => {
    if (!request) return;
    for (const control of dialog.querySelectorAll('button,input,select')) control.disabled=true;
    apply.textContent = '正在导入…';
    try {
      const result = await post('import/apply', request.body);
      if (result.key_changed) localStorage.setItem('quantix_api_key', request.key.trim());
      sessionStorage.setItem('config-restored', `已导入。原配置备份在 ${result.backup}。${result.warning}`);
      const url = new URL(location.href);
      url.searchParams.delete('api_key');
      location.replace(url.href.split('#')[0]);
    } catch (err) {
      get('restore-error').textContent = err.message;
      apply.textContent = '确认导入';
      for (const control of dialog.querySelectorAll('button,input,select')) control.disabled=false;
    }
  };
  const message = sessionStorage.getItem('config-restored');
  if (message) {
    sessionStorage.removeItem('config-restored');
    get('backup-result').textContent = message;
    async function refreshResults(){
      try { const rows=await api('/api/devices');get('restore-runtime').textContent=rows.map(d=>`${d.name} · ${!d.enabled?'已停用':({online:'在线',offline:'离线',error:'异常'}[d.runtime.status]||'连接中')}`).join('　'); }
      catch {get('restore-runtime').textContent='读取设备状态失败，请检查设备管理';}
    }
    refreshResults();setTimeout(refreshResults,3000);setTimeout(refreshResults,10000);
    document.querySelector('[data-tab="settings"]').click();
  }
}
