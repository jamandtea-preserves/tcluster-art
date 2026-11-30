// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// ── DOM refs ──

const errorEl = document.getElementById('error');
const instancesEl = document.getElementById('instances');
const workspacesEl = document.getElementById('workspaces');
const gpuNodesEl = document.getElementById('gpu-nodes');
const createForm = document.getElementById('create-form');
const nameInput = document.getElementById('workspace-name');

// ── Utilities ──

function escapeHtml(str) {
  const div = document.createElement('div');
  div.textContent = str;
  return div.innerHTML;
}

function formatDate(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  return d.toLocaleDateString('en-US', {
    month: 'short', day: 'numeric', year: 'numeric',
    hour: '2-digit', minute: '2-digit',
  });
}

function formatFileSize(mb) {
  if (mb == null) return '';
  if (mb >= 1024) return (mb / 1024).toFixed(1) + ' GB';
  return mb.toFixed(1) + ' MB';
}

function copyToClipboard(text) {
  navigator.clipboard.writeText(text).then(() => {
    const el = document.getElementById('copy-feedback');
    el.classList.add('visible');
    setTimeout(() => el.classList.remove('visible'), 1500);
  });
}

function showError(msg) {
  errorEl.textContent = msg;
  errorEl.hidden = false;
  setTimeout(() => { errorEl.hidden = true; }, 5000);
}

// ── API helper ──

async function api(path, opts = {}) {
  const res = await fetch('/api' + path, {
    headers: { 'Content-Type': 'application/json' },
    ...opts,
  });
  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new Error(body.error || `Request failed: ${res.status}`);
  }
  if (res.status === 204) return null;
  return res.json();
}

// ── Tab navigation ──

const tabBtns = document.querySelectorAll('.tab-btn');
const tabContents = document.querySelectorAll('.tab-content');

function switchTab(tabId) {
  tabBtns.forEach(btn => {
    btn.classList.toggle('active', btn.dataset.tab === tabId);
  });
  tabContents.forEach(el => {
    el.classList.toggle('active', el.id === 'tab-' + tabId);
  });
  window.location.hash = tabId;
  // Trigger data load for the tab
  refreshActiveTab();
}

tabBtns.forEach(btn => {
  btn.addEventListener('click', () => switchTab(btn.dataset.tab));
});

// Hash-based deep linking
function initTabFromHash() {
  const hash = window.location.hash.replace('#', '');
  const validTabs = ['instances', 'models', 'datasets', 'lora-training', 'workflows', 'mcp'];
  if (validTabs.includes(hash)) {
    switchTab(hash);
  } else {
    switchTab('instances');
  }
}

window.addEventListener('hashchange', () => {
  const hash = window.location.hash.replace('#', '');
  const validTabs = ['instances', 'models', 'datasets', 'lora-training', 'workflows', 'mcp'];
  if (validTabs.includes(hash)) {
    switchTab(hash);
  }
});

// ── Instances tab (carried forward from dashboard) ──

function renderInstances(instances) {
  if (!instances.length) {
    instancesEl.innerHTML = '<div class="empty">No instances</div>';
    return;
  }
  instancesEl.innerHTML = instances.map(inst => `
    <div class="card">
      <div class="card-info">
        <span class="status-dot ${escapeHtml(inst.status)}"></span>
        ${inst.url && inst.status === 'running'
          ? `<a class="name" href="${escapeHtml(inst.url)}" target="_blank">${escapeHtml(inst.workspace)}</a>`
          : `<span class="name">${escapeHtml(inst.workspace)}</span>`
        }
        <span class="status-label">${escapeHtml(inst.status)}</span>
      </div>
      <div class="card-actions">
        ${inst.status === 'stopped'
          ? `<button onclick="window.startInstance('${escapeHtml(inst.workspace)}')">Start</button>
             <button class="danger" onclick="window.deleteInstance('${escapeHtml(inst.workspace)}', this)">Delete</button>`
          : `<button onclick="window.stopInstance('${escapeHtml(inst.workspace)}')">Stop</button>`
        }
      </div>
    </div>
  `).join('');
}

function renderWorkspaces(workspaces) {
  if (!workspaces.length) {
    workspacesEl.innerHTML = '<div class="empty">No workspaces</div>';
    return;
  }
  workspacesEl.innerHTML = workspaces.map(ws => `
    <div class="card">
      <div class="card-info">
        <span class="name">${escapeHtml(ws.name)}</span>
        <span class="status-label">${ws.created ? ws.created.split('T')[0] : ''}</span>
      </div>
      <div class="card-actions">
        ${!ws.hasInstance
          ? `<button onclick="window.startInstance('${escapeHtml(ws.name)}')">Start</button>`
          : ''
        }
        ${!ws.hasInstance
          ? `<button class="danger" onclick="window.deleteWorkspace('${escapeHtml(ws.name)}', this)">Delete</button>`
          : ''
        }
      </div>
    </div>
  `).join('');
}

function renderGPUNodes(summary) {
  if (summary.total === 0) {
    gpuNodesEl.textContent = 'GPU Nodes: none';
    return;
  }
  let text = `GPU Nodes: ${summary.ready} ready`;
  const provisioning = summary.total - summary.ready;
  if (provisioning > 0) {
    text += `, ${provisioning} provisioning`;
  }
  gpuNodesEl.textContent = text;
}

async function refreshInstances() {
  try {
    const [instances, workspaces, gpuNodes] = await Promise.all([
      api('/instances'),
      api('/workspaces'),
      api('/nodes/gpu-summary'),
    ]);
    renderInstances(instances);
    renderWorkspaces(workspaces);
    renderGPUNodes(gpuNodes);
  } catch (err) {
    showError(err.message);
  }
}

window.startInstance = async function(workspace) {
  try {
    await api(`/instances/${encodeURIComponent(workspace)}/start`, { method: 'POST' });
    await refreshInstances();
  } catch (err) {
    showError(err.message);
  }
};

window.stopInstance = async function(workspace) {
  try {
    await api(`/instances/${encodeURIComponent(workspace)}/stop`, { method: 'POST' });
    await refreshInstances();
  } catch (err) {
    showError(err.message);
  }
};

window.deleteInstance = async function(workspace, btn) {
  if (!confirm(`Delete instance "${workspace}"? This removes the deployment and service.`)) return;
  if (btn) { btn.disabled = true; btn.textContent = 'Deleting...'; }
  try {
    await api(`/instances/${encodeURIComponent(workspace)}`, { method: 'DELETE' });
    await refreshInstances();
  } catch (err) {
    showError(err.message);
    if (btn) { btn.disabled = false; btn.textContent = 'Delete'; }
  }
};

window.deleteWorkspace = async function(name, btn) {
  if (!confirm(`Delete workspace "${name}"? This permanently deletes the workspace volume and all its data.`)) return;
  if (btn) { btn.disabled = true; btn.textContent = 'Deleting...'; }
  try {
    await api(`/workspaces/${encodeURIComponent(name)}`, { method: 'DELETE' });
    await refreshInstances();
  } catch (err) {
    showError(err.message);
    if (btn) { btn.disabled = false; btn.textContent = 'Delete'; }
  }
};

createForm.addEventListener('submit', async (e) => {
  e.preventDefault();
  const name = nameInput.value.trim();
  if (!name) return;
  try {
    await api('/workspaces', {
      method: 'POST',
      body: JSON.stringify({ name }),
    });
    nameInput.value = '';
    await refreshInstances();
  } catch (err) {
    showError(err.message);
  }
});

// ── Datasets tab ──

let currentDatasetId = null;

function renderDatasetsList(datasets) {
  const el = document.getElementById('datasets-list');
  if (!datasets || !datasets.length) {
    el.innerHTML = '<div class="empty">No datasets yet. Create one to get started.</div>';
    return;
  }
  el.innerHTML = datasets.map(ds => `
    <div class="dataset-card" onclick="window.openDataset('${escapeHtml(ds.id)}')">
      <div class="dataset-card-info">
        <span class="status-dot ${escapeHtml(ds.status)}"></span>
        <span class="name">${escapeHtml(ds.name)}</span>
        <span class="type-badge ${escapeHtml(ds.type)}">${escapeHtml(ds.type)}</span>
      </div>
      <div class="dataset-meta">
        <span>${ds.image_count} images</span>
        <span>${escapeHtml(ds.trigger_word)}</span>
        <span>${formatDate(ds.created_at)}</span>
      </div>
    </div>
  `).join('');
}

async function refreshDatasets() {
  try {
    const datasets = await api('/datasets');
    renderDatasetsList(datasets);
  } catch (err) {
    showError(err.message);
  }
}

window.showCreateDataset = function() {
  document.getElementById('create-dataset-form').hidden = false;
};

window.hideCreateDataset = function() {
  document.getElementById('create-dataset-form').hidden = true;
  document.getElementById('dataset-name').value = '';
  document.getElementById('dataset-trigger').value = '';
};

window.createDataset = async function() {
  const name = document.getElementById('dataset-name').value.trim();
  const type = document.querySelector('input[name="dataset-type"]:checked').value;
  const triggerWord = document.getElementById('dataset-trigger').value.trim();
  if (!name || !triggerWord) {
    showError('Name and trigger word are required');
    return;
  }
  try {
    const ds = await api('/datasets', {
      method: 'POST',
      body: JSON.stringify({ name, type, trigger_word: triggerWord }),
    });
    window.hideCreateDataset();
    await refreshDatasets();
    window.openDataset(ds.id);
  } catch (err) {
    showError(err.message);
  }
};

window.openDataset = async function(id) {
  currentDatasetId = id;
  document.getElementById('datasets-list-view').hidden = true;
  document.getElementById('dataset-detail-view').hidden = false;
  await refreshDatasetDetail(id);
};

window.showDatasetsList = function() {
  currentDatasetId = null;
  document.getElementById('datasets-list-view').hidden = false;
  document.getElementById('dataset-detail-view').hidden = true;
  refreshDatasets();
};

async function refreshDatasetDetail(id) {
  try {
    const ds = await api(`/datasets/${encodeURIComponent(id)}`);
    renderDatasetDetail(ds);
  } catch (err) {
    showError(err.message);
  }
}

function renderDatasetDetail(ds) {
  const el = document.getElementById('dataset-detail');
  el.innerHTML = `
    <div class="detail-header">
      <h2 style="text-transform:none; letter-spacing:normal;">${escapeHtml(ds.name)}</h2>
      <div class="detail-header-actions">
        <button onclick="window.autoCaptionDataset('${escapeHtml(ds.id)}')">Auto-Caption</button>
        <button class="danger" onclick="window.deleteDataset('${escapeHtml(ds.id)}')">Delete</button>
      </div>
    </div>
    <div class="detail-meta">
      <div class="detail-meta-item">
        <span class="meta-label">Type:</span>
        <span class="meta-value"><span class="type-badge ${escapeHtml(ds.type)}">${escapeHtml(ds.type)}</span></span>
      </div>
      <div class="detail-meta-item">
        <span class="meta-label">Trigger:</span>
        <span class="meta-value">${escapeHtml(ds.trigger_word)}</span>
      </div>
      <div class="detail-meta-item">
        <span class="meta-label">Status:</span>
        <span class="meta-value"><span class="status-dot ${escapeHtml(ds.status)}" style="display:inline-block;vertical-align:middle;margin-right:0.3rem;"></span>${escapeHtml(ds.status)}</span>
      </div>
      <div class="detail-meta-item">
        <span class="meta-label">Images:</span>
        <span class="meta-value">${ds.image_count}</span>
      </div>
      <div class="detail-meta-item">
        <span class="meta-label">Created:</span>
        <span class="meta-value">${formatDate(ds.created_at)}</span>
      </div>
    </div>

    <div id="upload-zone" class="upload-zone" onclick="document.getElementById('file-input').click()">
      <div class="upload-zone-text">
        <strong>Drop images here</strong> or click to browse<br>
        PNG, JPG, WebP
      </div>
      <input type="file" id="file-input" multiple accept="image/*" hidden>
    </div>
    <div id="upload-progress" hidden>
      <div class="progress-bar-container">
        <div id="progress-bar-fill" class="progress-bar-fill" style="width:0%"></div>
        <div id="progress-bar-text" class="progress-bar-text">Uploading...</div>
      </div>
    </div>

    <div id="dataset-images" class="image-grid">
      ${renderDatasetImages(ds.images || [])}
    </div>
  `;

  // Set up drag-and-drop and file input handlers
  setupUploadHandlers(ds.id);
}

function renderDatasetImages(images) {
  if (!images || !images.length) {
    return '<div class="empty">No images yet. Upload some above.</div>';
  }
  return images.map(img => `
    <div class="image-card">
      <img src="${img.url ? escapeHtml(img.url) : ''}"
           alt="${escapeHtml(img.name)}"
           onerror="this.outerHTML='<div class=\\'image-placeholder\\'>No preview</div>'"
           ${!img.url ? 'style="display:none"' : ''}>
      <div class="image-caption"
           onclick="window.startEditCaption(this, '${escapeHtml(img.name)}', '${escapeHtml((img.caption || '').replace(/'/g, "\\'"))}')">
        ${img.caption ? escapeHtml(img.caption) : '<em style="color:#555">Click to add caption</em>'}
      </div>
    </div>
  `).join('');
}

function setupUploadHandlers(datasetId) {
  const zone = document.getElementById('upload-zone');
  const fileInput = document.getElementById('file-input');
  if (!zone || !fileInput) return;

  zone.addEventListener('dragover', (e) => {
    e.preventDefault();
    zone.classList.add('drag-over');
  });

  zone.addEventListener('dragleave', () => {
    zone.classList.remove('drag-over');
  });

  zone.addEventListener('drop', (e) => {
    e.preventDefault();
    zone.classList.remove('drag-over');
    const files = Array.from(e.dataTransfer.files).filter(f => f.type.startsWith('image/'));
    if (files.length) uploadFiles(datasetId, files);
  });

  fileInput.addEventListener('change', () => {
    const files = Array.from(fileInput.files);
    if (files.length) uploadFiles(datasetId, files);
    fileInput.value = '';
  });
}

async function uploadFiles(datasetId, files) {
  const progressEl = document.getElementById('upload-progress');
  const fillEl = document.getElementById('progress-bar-fill');
  const textEl = document.getElementById('progress-bar-text');
  progressEl.hidden = false;

  try {
    // Request presigned URLs
    const filenames = files.map(f => f.name);
    const urls = await api(`/datasets/${encodeURIComponent(datasetId)}/upload-urls`, {
      method: 'POST',
      body: JSON.stringify({ filenames }),
    });

    // Upload files directly to S3 with progress tracking
    let completed = 0;
    const total = files.length;

    const uploadPromises = files.map((file, i) => {
      const presigned = urls.find(u => u.filename === file.name) || urls[i];
      if (!presigned) return Promise.resolve();

      return new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();
        xhr.open('PUT', presigned.url);
        xhr.setRequestHeader('Content-Type', file.type || 'application/octet-stream');
        xhr.upload.addEventListener('progress', () => {
          // Update overall progress
          const pct = Math.round(((completed + (xhr.upload.loaded || 0) / (xhr.upload.total || 1)) / total) * 100);
          fillEl.style.width = pct + '%';
          textEl.textContent = `Uploading ${completed + 1}/${total}...`;
        });
        xhr.addEventListener('load', () => {
          completed++;
          fillEl.style.width = Math.round((completed / total) * 100) + '%';
          textEl.textContent = `Uploaded ${completed}/${total}`;
          if (xhr.status >= 200 && xhr.status < 300) {
            resolve();
          } else {
            reject(new Error(`Upload failed for ${file.name}: ${xhr.status}`));
          }
        });
        xhr.addEventListener('error', () => reject(new Error(`Upload failed for ${file.name}`)));
        xhr.send(file);
      });
    });

    await Promise.all(uploadPromises);
    textEl.textContent = `Uploaded ${total}/${total} - done!`;
    fillEl.style.width = '100%';

    // Refresh dataset detail to show new images
    setTimeout(async () => {
      progressEl.hidden = true;
      fillEl.style.width = '0%';
      await refreshDatasetDetail(datasetId);
    }, 1000);
  } catch (err) {
    showError(err.message);
    progressEl.hidden = true;
    fillEl.style.width = '0%';
  }
}

window.startEditCaption = function(el, imageName, currentCaption) {
  el.classList.add('editing');
  el.innerHTML = `
    <textarea onblur="window.saveCaption(this, '${escapeHtml(imageName)}')"
              onkeydown="if(event.key==='Enter'&&!event.shiftKey){event.preventDefault();this.blur()}">${escapeHtml(currentCaption)}</textarea>
  `;
  const textarea = el.querySelector('textarea');
  textarea.focus();
  textarea.setSelectionRange(textarea.value.length, textarea.value.length);
};

window.saveCaption = async function(textarea, imageName) {
  const caption = textarea.value.trim();
  const el = textarea.closest('.image-caption');
  el.classList.remove('editing');

  if (!currentDatasetId) return;

  try {
    await api(`/datasets/${encodeURIComponent(currentDatasetId)}/images/${encodeURIComponent(imageName)}/caption`, {
      method: 'PUT',
      body: JSON.stringify({ caption }),
    });
    el.innerHTML = caption ? escapeHtml(caption) : '<em style="color:#555">Click to add caption</em>';
  } catch (err) {
    showError(err.message);
    el.innerHTML = caption ? escapeHtml(caption) : '<em style="color:#555">Click to add caption</em>';
  }
};

window.autoCaptionDataset = async function(id) {
  if (!confirm('Run auto-captioning on this dataset? This will submit a GPU job.')) return;
  try {
    await api(`/datasets/${encodeURIComponent(id)}/caption`, { method: 'POST' });
    showError('Auto-captioning job submitted. Captions will appear when processing completes.');
  } catch (err) {
    showError(err.message);
  }
};

window.deleteDataset = async function(id) {
  if (!confirm('Delete this dataset and all its images? This cannot be undone.')) return;
  try {
    await api(`/datasets/${encodeURIComponent(id)}`, { method: 'DELETE' });
    window.showDatasetsList();
  } catch (err) {
    showError(err.message);
  }
};

// ── Training tab ──

// Fallback presets used when the server endpoint is unavailable.
const FALLBACK_PRESETS = [
  { id: 'character-quick', name: 'Character (Quick)', description: 'First draft character LoRA.', family: 'flux', params: { steps: 1000, learning_rate: '1e-4', lora_rank: 16, resolution: 1024 } },
  { id: 'character-quality', name: 'Character (Quality)', description: 'Final character LoRA.', family: 'flux', params: { steps: 2500, learning_rate: '5e-5', lora_rank: 32, resolution: 1024 } },
  { id: 'style', name: 'Style', description: 'FLUX style LoRA.', family: 'flux', params: { steps: 2000, learning_rate: '1e-4', lora_rank: 16, resolution: 1024 } },
  { id: 'object', name: 'Object', description: 'FLUX object LoRA.', family: 'flux', params: { steps: 1500, learning_rate: '1e-4', lora_rank: 16, resolution: 1024 } },
  { id: 'qwen-style', name: 'Qwen Style', description: 'Qwen-Image style LoRA.', family: 'qwen', params: { steps: 2500, learning_rate: '1e-4', lora_rank: 16, resolution: 1024 } },
  { id: 'qwen-character', name: 'Qwen Character', description: 'Qwen-Image character LoRA.', family: 'qwen', params: { steps: 2000, learning_rate: '5e-5', lora_rank: 32, resolution: 1024 } },
  { id: 'custom', name: 'Custom', description: 'Bring your own hyperparameters.', family: 'any', params: { steps: 0, learning_rate: '', lora_rank: 0, resolution: 0 } },
];

let presets = FALLBACK_PRESETS;
let selectedPreset = 'character-quick';
let activeSubTab = 'train';
let expandedJobId = null;
const jobDataCache = {};

// ── Sub-tab switching ──

window.switchSubTab = function(name) {
  activeSubTab = name;
  document.querySelectorAll('.sub-tab-content').forEach(el => {
    el.style.display = el.id === `subtab-${name}` ? '' : 'none';
  });
  document.querySelectorAll('.sub-tab-btn').forEach(btn => {
    btn.classList.toggle('active', btn.dataset.subtab === name);
  });
  refreshLoRATraining();
};

function getSelectedBaseModelFamily() {
  const modelEl = document.getElementById('train-model');
  if (!modelEl || !modelEl.value) return '';
  const v = modelEl.value.toLowerCase();
  if (v.includes('qwen')) return 'qwen';
  return 'flux';
}

function renderPresetCards() {
  const el = document.getElementById('preset-cards');
  if (!el) return;
  const family = getSelectedBaseModelFamily();
  el.innerHTML = presets.map(p => {
    const compatible = p.family === 'any' || !family || p.family === family;
    const paramsLine = p.params && p.params.steps
      ? `${p.params.steps} steps · rank ${p.params.lora_rank} · LR ${p.params.learning_rate}`
      : '';
    return `
    <div class="preset-card ${p.id === selectedPreset ? 'selected' : ''} ${!compatible ? 'incompatible' : ''}"
         onclick="window.selectPreset('${p.id}')">
      <div class="preset-card-name">${escapeHtml(p.name)}</div>
      <div class="preset-card-desc">${escapeHtml(p.description)}</div>
      ${paramsLine ? `<div class="preset-card-params">${escapeHtml(paramsLine)}</div>` : ''}
      ${!compatible ? `<div class="preset-compat-warn">Not optimized for selected model</div>` : ''}
    </div>
  `}).join('');
}

window.selectPreset = function(presetId) {
  selectedPreset = presetId;
  renderPresetCards();

  const preset = presets.find(p => p.id === presetId);
  const advancedEl = document.getElementById('advanced-params');

  if (presetId === 'custom') {
    advancedEl.classList.add('visible');
  } else if (preset && preset.params) {
    document.getElementById('train-steps').value = preset.params.steps || '';
    document.getElementById('train-lr').value = preset.params.learning_rate || '';
    document.getElementById('train-rank').value = preset.params.lora_rank || '';
    document.getElementById('train-resolution').value = preset.params.resolution || '';
  }
};

window.toggleAdvanced = function() {
  const el = document.getElementById('advanced-params');
  el.classList.toggle('visible');
};

function renderTrainingJobs(jobs, datasets) {
  const el = document.getElementById('training-jobs');
  if (!jobs || !jobs.length) {
    el.innerHTML = '<div class="empty">No training jobs yet.</div>';
    return;
  }
  // Sort newest first
  jobs.sort((a, b) => (b.started_at || '').localeCompare(a.started_at || ''));

  const dsMap = {};
  (datasets || []).forEach(d => { dsMap[d.id] = d; });

  el.innerHTML = jobs.map(job => {
    const ds = dsMap[job.dataset_id];
    const lineage = ds
      ? `${escapeHtml(ds.name)} (${ds.image_count} images)`
      : '';
    const cached = metricsCache[job.workflow_name];
    const sparklineHtml = cached ? renderSparkline(cached) : '';
    const etaHtml = cached ? renderETA(cached) : '';
    return `
    <div class="job-card" data-workflow-name="${escapeHtml(job.workflow_name)}" onclick="window.openTrainingJob('${escapeHtml(job.workflow_name)}')">
      <div class="job-info">
        <span class="status-dot ${escapeHtml(job.status)}"></span>
        <span class="name">${escapeHtml(job.lora_name || job.workflow_name)}</span>
        ${sparklineHtml}
      </div>
      <div class="job-meta">
        ${etaHtml}
        <span>${escapeHtml(job.status)}</span>
        <span>${formatDate(job.started_at)}</span>
      </div>
      ${lineage ? `<div class="job-lineage">${lineage}</div>` : ''}
    </div>
  `}).join('');

  // Start polling for running jobs
  startMetricsPolling(jobs.filter(j => j.status === 'Running'));
}

function updateJobListInPlace(jobs) {
  // Update existing job cards' status without replacing the DOM.
  // This preserves the expanded detail panel.
  const jobMap = {};
  (jobs || []).forEach(j => { jobMap[j.workflow_name] = j; });

  document.querySelectorAll('.job-card').forEach(card => {
    const name = card.dataset.workflowName;
    const job = jobMap[name];
    if (!job) return;
    // Update status dot
    const dot = card.querySelector('.status-dot');
    if (dot) { dot.className = `status-dot ${job.status}`; }
    // Update status text in meta
    const metaSpans = card.querySelectorAll('.job-meta span:not(.job-eta)');
    if (metaSpans.length >= 1) { metaSpans[0].textContent = job.status; }
  });
}

// ── Metrics polling + sparklines + ETA ──

const metricsCache = {};
let metricsPollingInterval = null;

function startMetricsPolling(runningJobs) {
  if (metricsPollingInterval) {
    clearInterval(metricsPollingInterval);
    metricsPollingInterval = null;
  }
  if (!runningJobs.length) return;

  // Fetch immediately, then every 10s
  const names = runningJobs.map(j => j.workflow_name);
  fetchAllMetrics(names);
  metricsPollingInterval = setInterval(() => {
    if (getActiveTab() !== 'lora-training') return;
    fetchAllMetrics(names);
  }, 10000);
}

async function fetchAllMetrics(workflowNames) {
  await Promise.all(workflowNames.map(async (name) => {
    try {
      const m = await api(`/training/jobs/${encodeURIComponent(name)}/metrics`);
      metricsCache[name] = m;
      updateJobCardInline(name);
    } catch (e) { /* metrics unavailable */ }
  }));
}

function updateJobCardInline(workflowName) {
  // Find the job card and update sparkline/ETA in-place
  const cards = document.querySelectorAll('.job-card');
  for (const card of cards) {
    if (card.getAttribute('onclick')?.includes(workflowName)) {
      const cached = metricsCache[workflowName];
      if (!cached) break;

      // Update or insert sparkline
      let sparkEl = card.querySelector('.job-sparkline');
      if (!sparkEl) {
        sparkEl = document.createElement('span');
        sparkEl.className = 'job-sparkline';
        card.querySelector('.job-info')?.appendChild(sparkEl);
      }
      sparkEl.innerHTML = renderSparklineSVG(cached);

      // Update or insert ETA
      let etaEl = card.querySelector('.job-eta');
      if (!etaEl) {
        etaEl = document.createElement('span');
        etaEl.className = 'job-eta';
        card.querySelector('.job-meta')?.prepend(etaEl);
      }
      etaEl.textContent = computeETAText(cached);
      break;
    }
  }
}

function renderSparkline(metrics) {
  if (!metrics?.series?.loss?.recent?.length) return '';
  return `<span class="job-sparkline">${renderSparklineSVG(metrics)}</span>`;
}

function renderSparklineSVG(metrics) {
  const points = metrics?.series?.loss?.recent;
  if (!points || points.length < 2) return '';

  const w = 100, h = 24, pad = 2;
  const values = points.map(p => p.value);
  const min = Math.min(...values);
  const max = Math.max(...values);
  const range = max - min || 1;

  const coords = values.map((v, i) => {
    const x = pad + (i / (values.length - 1)) * (w - 2 * pad);
    const y = pad + (1 - (v - min) / range) * (h - 2 * pad);
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  }).join(' ');

  return `<svg viewBox="0 0 ${w} ${h}" preserveAspectRatio="none">
    <polyline points="${coords}" fill="none" stroke="#646cff" stroke-width="1.5" stroke-linejoin="round"/>
  </svg>`;
}

function renderETA(metrics) {
  const text = computeETAText(metrics);
  return text ? `<span class="job-eta">${escapeHtml(text)}</span>` : '';
}

function computeETAText(metrics) {
  if (!metrics?.series?.loss?.latest_step || !metrics?.elapsed_seconds) return '';
  const stepsDone = metrics.series.loss.latest_step;
  const stepsTotal = parseInt(metrics.params?.steps || '0', 10);
  if (!stepsTotal || stepsDone >= stepsTotal) return '';
  const secPerStep = metrics.elapsed_seconds / stepsDone;
  const etaSec = (stepsTotal - stepsDone) * secPerStep;
  return `ETA ${formatDuration(etaSec)} · step ${stepsDone}/${stepsTotal}`;
}

function formatDuration(seconds) {
  if (seconds < 60) return `${Math.round(seconds)}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${Math.round(seconds % 60)}s`;
  return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`;
}

async function refreshTraining() {
  try {
    const jobs = await api('/training/jobs');
    renderTrainingJobs(jobs);
  } catch (err) {
    showError(err.message);
  }
}

// showTrainingForm kept for backward compatibility (form is now always visible)
window.showTrainingForm = function() {};
window.hideTrainingForm = function() {};
window.showTrainingList = function() {};

window.hideTrainingForm = function() {
  document.getElementById('training-form').hidden = true;
};

window.submitTraining = async function() {
  const datasetId = document.getElementById('train-dataset').value;
  const baseModel = document.getElementById('train-model').value;
  const loraName = document.getElementById('train-lora-name').value.trim();
  const triggerWord = document.getElementById('train-trigger').value.trim();
  const captionMode = document.querySelector('input[name="caption-mode"]:checked')?.value || 'auto';
  const skipCaption = captionMode !== 'auto';
  // DDP world size. The service layer defaults unset to 1 for HTTP
  // back-compat, so we always send an explicit value from the UI — the
  // dropdown defaults visually to "4" which is the recommended speedup.
  const numGpus = parseInt(document.getElementById('train-num-gpus').value, 10) || 1;

  if (!datasetId || !baseModel || !loraName) {
    showError('Dataset, base model, and LoRA name are required');
    return;
  }

  const body = {
    dataset_id: datasetId,
    base_model: baseModel,
    lora_name: loraName,
    trigger_word: triggerWord,
    preset: selectedPreset,
    skip_caption: skipCaption,
    num_gpus: numGpus,
  };

  // Add custom params if using custom preset or if advanced is visible
  if (selectedPreset === 'custom') {
    const steps = parseInt(document.getElementById('train-steps').value, 10);
    const lr = document.getElementById('train-lr').value.trim();
    const rank = parseInt(document.getElementById('train-rank').value, 10);
    const resolution = parseInt(document.getElementById('train-resolution').value, 10);
    const sampleInterval = parseInt(document.getElementById('train-sample-interval').value, 10);
    const samplePromptsRaw = document.getElementById('train-sample-prompts').value.trim();
    const samplePrompts = samplePromptsRaw
      ? JSON.stringify(samplePromptsRaw.split('\n').filter(s => s.trim()))
      : '';

    if (steps || lr || rank || resolution || sampleInterval || samplePrompts) {
      body.custom_params = {};
      if (steps) body.custom_params.steps = steps;
      if (lr) body.custom_params.learning_rate = lr;
      if (rank) body.custom_params.lora_rank = rank;
      if (resolution) body.custom_params.resolution = resolution;
      if (sampleInterval) body.custom_params.sample_interval = sampleInterval;
      if (samplePrompts) body.custom_params.sample_prompts = samplePrompts;
    }
  }

  try {
    await api('/training/jobs', {
      method: 'POST',
      body: JSON.stringify(body),
    });
    // Switch to Jobs sub-tab to see the new job
    switchSubTab('jobs');
  } catch (err) {
    showError(err.message);
  }
};

window.openTrainingJob = async function(id) {
  // Toggle: clicking the same card deselects it
  if (expandedJobId === id) {
    expandedJobId = null;
    document.querySelectorAll('.job-card').forEach(c => c.classList.remove('active'));
    const panel = document.getElementById('job-detail-panel');
    if (panel) panel.innerHTML = '<div class="empty">Select a job to view details</div>';
    return;
  }

  expandedJobId = id;
  // Highlight selected card
  document.querySelectorAll('.job-card').forEach(c => {
    c.classList.toggle('active', c.dataset.workflowName === id);
  });

  const panel = document.getElementById('job-detail-panel');
  if (!panel) return;
  panel.innerHTML = '<div class="empty">Loading...</div>';

  try {
    const job = await api(`/training/jobs/${encodeURIComponent(id)}`);
    jobDataCache[id] = job;

    // Fetch metrics and checkpoints (best-effort)
    let metrics = null;
    let checkpoints = [];
    if (job.status === 'Running' || job.status === 'Succeeded') {
      const [m, c] = await Promise.all([
        api(`/training/jobs/${encodeURIComponent(id)}/metrics`).catch(() => null),
        api(`/training/jobs/${encodeURIComponent(id)}/checkpoints`).catch(() => []),
      ]);
      metrics = m;
      checkpoints = c || [];
    }

    const systemMetricsHtml = renderSystemMetrics(metrics);
    const checkpointsHtml = renderCheckpoints(checkpoints, job.lora_name);

    // Build sample image preview if available
    let sampleImageHtml = '';
    if (metrics?.run_id && metrics?.series?.loss?.latest_step) {
      const sampleInterval = parseInt(metrics.params?.sample_interval || '500', 10);
      if (sampleInterval > 0) {
        const latestSampleStep = Math.floor(metrics.series.loss.latest_step / sampleInterval) * sampleInterval;
        if (latestSampleStep > 0) {
          const sampleUrl = `/api/mlflow/artifacts?run_id=${encodeURIComponent(metrics.run_id)}&path=samples/prompt-0/step_${String(latestSampleStep).padStart(6, '0')}.png`;
          sampleImageHtml = `
            <div style="margin-top: 0.75rem;">
              <strong>Latest Sample (step ${latestSampleStep})</strong>
              <div style="margin-top: 0.5rem;">
                <img src="${escapeHtml(sampleUrl)}" alt="Training sample at step ${latestSampleStep}"
                     style="max-width: 256px; border-radius: 6px; border: 1px solid #333;"
                     onerror="this.parentElement.innerHTML='<span style=\\'color:#666\\'>No samples yet</span>'">
              </div>
            </div>
          `;
        }
      }
    }

    panel.innerHTML = `
      <h3 style="margin-top:0">${escapeHtml(job.lora_name || job.workflow_name)}</h3>
      <p>Status: <span class="status-dot ${escapeHtml(job.status)}" style="display:inline-block;vertical-align:middle;margin-right:0.3rem;"></span>${escapeHtml(job.status)}${job.message ? ' — ' + escapeHtml(job.message) : ''}</p>
      ${job.base_model ? `<p>Base model: ${escapeHtml(job.base_model)}</p>` : ''}
      ${job.preset ? `<p>Preset: ${escapeHtml(job.preset)}</p>` : ''}
      ${job.started_at ? `<p>Started: ${formatDate(job.started_at)}</p>` : ''}
      ${job.finished_at ? `<p>Finished: ${formatDate(job.finished_at)}</p>` : ''}
      ${job.mlflow_run_url ? `<p>MLflow: <a href="${escapeHtml(job.mlflow_run_url)}" target="_blank" rel="noopener noreferrer">View live metrics →</a></p>` : ''}
      ${systemMetricsHtml}
      ${sampleImageHtml}
      ${checkpointsHtml}
      <div style="margin-top: 0.75rem;">
        <button class="btn-small" onclick="window.cloneAndEdit('${escapeHtml(id)}')">Clone & Edit</button>
      </div>
    `;
  } catch (err) {
    showError(err.message);
  }
};

// ── Clone & Edit ──

window.cloneAndEdit = function(workflowId) {
  let job = jobDataCache[workflowId];
  // Fall back to metrics cache if job data was lost (Argo GC'd)
  if (!job && metricsCache[workflowId]) {
    const m = metricsCache[workflowId];
    job = {
      base_model: m.params?.base_model || m.tags?.base_model,
      lora_name: m.params?.output_name,
      trigger_word: m.params?.trigger_word,
      dataset_id: m.tags?.dataset_id,
    };
  }
  if (!job) return;

  // Pre-fill form fields
  const modelEl = document.getElementById('train-model');
  if (modelEl && job.base_model) {
    // Try to match the base_model value in the dropdown
    for (const opt of modelEl.options) {
      if (opt.value === job.base_model || opt.textContent.includes(job.base_model)) {
        modelEl.value = opt.value;
        break;
      }
    }
  }
  // Keep the same name — reusing it creates a new MLflow version, not a collision
  document.getElementById('train-lora-name').value = job.lora_name || '';
  if (job.trigger_word) {
    document.getElementById('train-trigger').value = job.trigger_word;
  }
  // Try to match dataset
  const dsEl = document.getElementById('train-dataset');
  if (dsEl && job.dataset_id) {
    dsEl.value = job.dataset_id;
  }

  // Pre-fill advanced params and show them
  const steps = job.steps || (metricsCache[workflowId]?.params?.steps);
  const lr = job.learning_rate || (metricsCache[workflowId]?.params?.learning_rate);
  const rank = job.lora_rank || (metricsCache[workflowId]?.params?.lora_rank);
  const resolution = job.resolution || (metricsCache[workflowId]?.params?.resolution);

  if (steps) document.getElementById('train-steps').value = steps;
  if (lr) document.getElementById('train-lr').value = lr;
  if (rank) document.getElementById('train-rank').value = rank;
  if (resolution) document.getElementById('train-resolution').value = resolution;

  // Fill sample params from metrics cache (MLflow params)
  const sampleInterval = metricsCache[workflowId]?.params?.sample_interval;
  if (sampleInterval) {
    const el = document.getElementById('train-sample-interval');
    if (el) el.value = sampleInterval;
  }

  // Select 'custom' preset since we're providing specific params
  selectedPreset = 'custom';
  renderPresetCards();
  document.getElementById('advanced-params').classList.add('visible');

  // Switch to Train sub-tab
  switchSubTab('train');
};

function incrementName(name) {
  if (!name) return '';
  const match = name.match(/^(.+)-v(\d+)$/);
  if (match) return `${match[1]}-v${parseInt(match[2]) + 1}`;
  return `${name}-v2`;
}

function renderSystemMetrics(metrics) {
  if (!metrics || !metrics.latest) return '';
  const latest = metrics.latest;

  const gpuUtil = latest['system/gpu_0_utilization_percentage'];
  const gpuMem = latest['system/gpu_0_memory_usage_megabytes'];
  const gpuMemPct = latest['system/gpu_0_memory_usage_percentage'];
  const gpuPower = latest['system/gpu_0_power_usage_watts'];
  const cpuPct = latest['system/cpu_utilization_percentage'];
  const ramMB = latest['system/system_memory_usage_megabytes'];

  if (!gpuUtil) return '';

  const gpuMemGB = gpuMem ? (gpuMem.value / 1024).toFixed(1) : '?';

  return `
    <div class="system-metrics-panel">
      <div class="system-metrics-row">
        <span>GPU: ${gpuUtil.value.toFixed(0)}% util</span>
        <span>${gpuMemGB} GB${gpuMemPct ? ` (${gpuMemPct.value.toFixed(0)}%)` : ''}</span>
        ${gpuPower ? `<span>${gpuPower.value.toFixed(0)} W</span>` : ''}
      </div>
      <div class="system-metrics-row">
        ${cpuPct ? `<span>CPU: ${cpuPct.value.toFixed(0)}%</span>` : ''}
        ${ramMB ? `<span>RAM: ${(ramMB.value / 1024).toFixed(1)} GB</span>` : ''}
      </div>
    </div>
  `;
}

function renderCheckpoints(checkpoints, loraName) {
  if (!checkpoints || !checkpoints.length) return '';
  return `
    <div style="margin-top: 0.75rem;">
      <strong>Checkpoints</strong>
      <div class="checkpoint-list">
        ${checkpoints.map(cp => `
          <div class="checkpoint-row">
            <span>${escapeHtml(cp.name)} (step ${cp.step}, ${cp.size_mb.toFixed(1)} MB)</span>
            <div style="display:flex; gap:0.5rem;">
              <button class="btn-small" onclick="window.promoteCheckpoint('${escapeHtml(cp.s3_key)}', '${escapeHtml(loraName || 'lora')}-step-${cp.step}')">Use in ComfyUI</button>
              <a href="${escapeHtml(cp.download_url)}" download class="btn-small">Download</a>
            </div>
          </div>
        `).join('')}
      </div>
    </div>
  `;
}

window.promoteCheckpoint = async function(s3Key, loraName) {
  try {
    const resp = await api('/loras/promote', {
      method: 'POST',
      body: JSON.stringify({ s3_key: s3Key, lora_name: loraName }),
    });
    alert(`Promoted to ${resp.efs_path}. Available in ComfyUI's LoRA picker.`);
  } catch (err) {
    showError('Promote failed: ' + err.message);
  }
};

// ── LoRAs tab ──

function renderLoRAsList(loras) {
  const el = document.getElementById('loras-grid');
  if (!loras || !loras.length) {
    el.innerHTML = '<div class="empty">No LoRAs yet. Train one from the Training tab.</div>';
    return;
  }
  el.innerHTML = loras.map(lora => `
    <div class="lora-card" onclick="window.openLoRA('${escapeHtml(lora.id)}')">
      <div class="image-placeholder">LoRA</div>
      <div class="lora-card-body">
        <div class="lora-card-name">${escapeHtml(lora.name)}</div>
        ${lora.trigger_word ? `
          <div class="lora-card-trigger">
            ${escapeHtml(lora.trigger_word)}
            <span class="copy-btn" onclick="event.stopPropagation(); window.copyTrigger('${escapeHtml(lora.trigger_word)}')" title="Copy trigger word">&#9776;</span>
          </div>
        ` : ''}
        <div class="lora-card-details">
          <span>${escapeHtml(lora.base_model)}</span>
          <span>${escapeHtml(lora.status)}</span>
        </div>
      </div>
    </div>
  `).join('');
}

// ── Combined LoRA Training tab ──

let selectedLoRAId = null;

async function refreshLoRATraining() {
  try {
    const [loras, jobs, datasets, models, serverPresets] = await Promise.all([
      api('/loras'),
      api('/training/jobs'),
      api('/datasets'),
      api('/models'),
      api('/training/presets').catch(() => null),
    ]);
    if (serverPresets && serverPresets.length) {
      presets = serverPresets;
    }

    // Only render the active sub-tab to avoid clobbering state
    switch (activeSubTab) {
      case 'train':
        populateTrainingDropdowns(datasets, models);
        renderPresetCards();
        break;
      case 'jobs':
        if (expandedJobId) {
          // Don't full-re-render — update status/sparklines in place
          // so the expanded detail panel isn't destroyed
          updateJobListInPlace(jobs);
        } else {
          renderTrainingJobs(jobs, datasets);
        }
        Object.keys(metricsCache).forEach(updateJobCardInline);
        break;
      case 'loras':
        renderLoRAsCompact(loras);
        break;
    }
  } catch (err) {
    showError(err.message);
  }
}

function renderLoRAsCompact(loras) {
  const el = document.getElementById('loras-list');
  if (!loras || !loras.length) {
    el.innerHTML = '<div class="empty">No LoRAs trained yet.</div>';
    return;
  }
  el.innerHTML = loras.map(lora => `
    <div class="lora-compact ${selectedLoRAId === lora.id ? 'active' : ''}"
         onclick="window.selectLoRA('${escapeHtml(lora.id)}')">
      <div class="lora-compact-header">
        <span class="lora-compact-name">${escapeHtml(lora.name)}</span>
        <span class="type-badge ${escapeHtml(lora.training_type || '')}">${escapeHtml(lora.training_type || '')}</span>
      </div>
      <div class="lora-compact-meta">
        ${lora.trigger_word ? `
          <span class="lora-compact-trigger" onclick="event.stopPropagation(); copyToClipboard('${escapeHtml(lora.trigger_word)}')" title="Copy trigger word">
            ${escapeHtml(lora.trigger_word)} &#x2398;
          </span>
        ` : ''}
        <span>${escapeHtml(lora.base_model || '')}</span>
        <span>${escapeHtml(lora.status || '')}</span>
      </div>
    </div>
  `).join('');
}

function populateTrainingDropdowns(datasets, models) {
  const datasetEl = document.getElementById('train-dataset');
  const modelEl = document.getElementById('train-model');
  // Only populate if empty (avoid overwriting user selection)
  if (datasetEl && datasetEl.options.length <= 1) {
    datasetEl.innerHTML = '<option value="">Select dataset...</option>' +
      (datasets || []).map(d => `<option value="${escapeHtml(d.id)}" data-trigger="${escapeHtml(d.trigger_word || '')}">${escapeHtml(d.name)} (${d.image_count} images)</option>`).join('');
    // Auto-fill trigger word when dataset is selected
    datasetEl.addEventListener('change', () => {
      const opt = datasetEl.options[datasetEl.selectedIndex];
      if (opt && opt.dataset.trigger) {
        document.getElementById('train-trigger').value = opt.dataset.trigger;
      }
    });
  }
  if (modelEl && modelEl.options.length <= 1) {
    modelEl.innerHTML = '<option value="">Select model...</option>' +
      (models || []).map(m => `<option value="${escapeHtml(m.path)}">${escapeHtml(m.name)}</option>`).join('');
    // Re-render preset cards when model changes to update compatibility badges
    modelEl.addEventListener('change', () => renderPresetCards());
  }
}

window.selectLoRA = async function(id) {
  selectedLoRAId = id;
  // Highlight active in list
  document.querySelectorAll('.lora-compact').forEach(el => el.classList.remove('active'));
  event.currentTarget.classList.add('active');
  // Show detail inline
  const detailEl = document.getElementById('lora-detail-inline');
  detailEl.hidden = false;
  try {
    const lora = await api(`/loras/${id}`);
    detailEl.innerHTML = `
      <h3>${escapeHtml(lora.name)}</h3>
      ${lora.trigger_word ? `<p>Trigger: <code>${escapeHtml(lora.trigger_word)}</code>
        <span class="lora-compact-trigger" onclick="copyToClipboard('${escapeHtml(lora.trigger_word)}')" style="cursor:pointer">copy</span></p>` : ''}
      <p>Base model: ${escapeHtml(lora.base_model || 'unknown')}</p>
      <p>Type: ${escapeHtml(lora.training_type || 'unknown')}</p>
      <p>Status: ${escapeHtml(lora.status || '')}</p>
      ${lora.file_path ? `<p>File: ${escapeHtml(lora.file_path)}</p>` : ''}
      ${lora.file_size_mb ? `<p>Size: ${lora.file_size_mb.toFixed(1)} MB</p>` : ''}
      ${lora.created_at ? `<p>Created: ${formatDate(lora.created_at)}</p>` : ''}
      ${lora.sample_images && lora.sample_images.length ? `
        <div style="margin-top: 0.75rem;">
          <h4>Samples</h4>
          <div class="image-grid" style="grid-template-columns: repeat(auto-fill, minmax(120px, 1fr));">
            ${lora.sample_images.map(url => `<img src="${escapeHtml(url)}" alt="Sample" style="border-radius:4px; width:100%;">`).join('')}
          </div>
        </div>
      ` : ''}
    `;
  } catch (err) {
    detailEl.innerHTML = `<p class="error">Failed to load: ${escapeHtml(err.message)}</p>`;
  }
};

// Keep old openLoRA for backward compatibility but redirect
window.openLoRA = window.selectLoRA;

window.showLoRAsList = function() {
  selectedLoRAId = null;
  document.getElementById('lora-detail-inline').hidden = true;
  document.querySelectorAll('.lora-compact').forEach(el => el.classList.remove('active'));
};

async function refreshLoRADetail(id) {
  try {
    const lora = await api(`/loras/${encodeURIComponent(id)}`);
    renderLoRADetail(lora);
  } catch (err) {
    showError(err.message);
  }
}

function renderLoRADetail(lora) {
  const el = document.getElementById('lora-detail');

  const sampleImagesHtml = lora.sample_images && lora.sample_images.length
    ? `<h2 style="margin-top:1.5rem;">Sample Images</h2>
       <div class="image-grid">
         ${lora.sample_images.map(url => `
           <div class="image-card">
             <img src="${escapeHtml(url)}" alt="Sample"
                  onerror="this.outerHTML='<div class=\\'image-placeholder\\'>No preview</div>'">
           </div>
         `).join('')}
       </div>`
    : '';

  const paramsHtml = lora.training_params && Object.keys(lora.training_params).length
    ? `<h2 style="margin-top:1.5rem;">Training Parameters</h2>
       <div class="detail-meta">
         ${Object.entries(lora.training_params).map(([k, v]) => `
           <div class="detail-meta-item">
             <span class="meta-label">${escapeHtml(k)}:</span>
             <span class="meta-value">${escapeHtml(String(v))}</span>
           </div>
         `).join('')}
       </div>`
    : '';

  const metricsHtml = lora.metrics && Object.keys(lora.metrics).length
    ? `<h2 style="margin-top:1.5rem;">Metrics</h2>
       <div class="detail-meta">
         ${Object.entries(lora.metrics).map(([k, v]) => `
           <div class="detail-meta-item">
             <span class="meta-label">${escapeHtml(k)}:</span>
             <span class="meta-value">${escapeHtml(String(v))}</span>
           </div>
         `).join('')}
       </div>`
    : '';

  el.innerHTML = `
    <div class="detail-header">
      <h2 style="text-transform:none; letter-spacing:normal;">${escapeHtml(lora.name)}</h2>
    </div>
    <div class="detail-meta">
      <div class="detail-meta-item">
        <span class="meta-label">Status:</span>
        <span class="meta-value"><span class="status-dot ${escapeHtml(lora.status)}" style="display:inline-block;vertical-align:middle;margin-right:0.3rem;"></span>${escapeHtml(lora.status)}</span>
      </div>
      ${lora.trigger_word ? `
      <div class="detail-meta-item">
        <span class="meta-label">Trigger:</span>
        <span class="meta-value">
          <span class="lora-card-trigger" style="display:inline-flex;">
            ${escapeHtml(lora.trigger_word)}
            <span class="copy-btn" onclick="window.copyTrigger('${escapeHtml(lora.trigger_word)}')" title="Copy">&#9776;</span>
          </span>
        </span>
      </div>` : ''}
      <div class="detail-meta-item">
        <span class="meta-label">Base Model:</span>
        <span class="meta-value">${escapeHtml(lora.base_model)}</span>
      </div>
      ${lora.training_type ? `
      <div class="detail-meta-item">
        <span class="meta-label">Type:</span>
        <span class="meta-value"><span class="type-badge ${escapeHtml(lora.training_type)}">${escapeHtml(lora.training_type)}</span></span>
      </div>` : ''}
      ${lora.file_size_mb ? `
      <div class="detail-meta-item">
        <span class="meta-label">Size:</span>
        <span class="meta-value">${formatFileSize(lora.file_size_mb)}</span>
      </div>` : ''}
      ${lora.lora_hash ? `
      <div class="detail-meta-item">
        <span class="meta-label">Hash:</span>
        <span class="meta-value">
          <code style="font-size:0.75rem">${escapeHtml(lora.lora_hash.substring(0, 16))}…</code>
          <span class="copy-btn" onclick="window.copyTrigger('${escapeHtml(lora.lora_hash)}')" title="Copy full hash">&#9776;</span>
        </span>
      </div>` : ''}
      <div class="detail-meta-item">
        <span class="meta-label">Created:</span>
        <span class="meta-value">${formatDate(lora.created_at)}</span>
      </div>
    </div>
    ${sampleImagesHtml}
    ${paramsHtml}
    ${metricsHtml}
  `;
}

window.copyTrigger = function(text) {
  copyToClipboard(text);
};

// ── Models tab ──

async function refreshModels() {
  try {
    const [folders, downloads] = await Promise.all([
      api('/models/all'),
      api('/models/downloads'),
    ]);
    renderAllModels(folders);
    renderDownloads(downloads);
  } catch (err) {
    showError(err.message);
  }
}

function renderAllModels(folders) {
  const el = document.getElementById('models-list');
  if (!folders || !folders.length) {
    el.innerHTML = '<div class="empty">No models found.</div>';
    return;
  }
  const sorted = [...folders].sort((a, b) => a.folder.localeCompare(b.folder));
  el.innerHTML = sorted.map(f => {
    const fileRows = f.files && f.files.length
      ? f.files.map(file => `
          <div class="model-file-row">
            <span class="model-file-name">${escapeHtml(file.name)}</span>
            <span class="model-file-size">${formatFileSize(file.size_mb)}</span>
          </div>
        `).join('')
      : '<div class="empty">(empty)</div>';
    return `
      <div class="model-folder-section">
        <div class="model-folder-header" onclick="this.parentElement.classList.toggle('collapsed')">
          <span class="model-folder-arrow"></span>
          <span class="model-folder-name">${escapeHtml(f.folder)}</span>
          <span class="model-folder-count">${f.files ? f.files.length : 0} files</span>
        </div>
        <div class="model-folder-files">
          ${fileRows}
        </div>
      </div>
    `;
  }).join('');
}

function renderDownloads(downloads) {
  const el = document.getElementById('downloads-list');
  if (!downloads || !downloads.length) {
    el.innerHTML = '<div class="empty">No downloads.</div>';
    return;
  }
  el.innerHTML = downloads.map(dl => {
    const statusClass = dl.status === 'Pending' ? 'pending'
      : dl.status === 'Running' ? 'processing'
      : dl.status === 'Succeeded' ? 'completed'
      : dl.status === 'Failed' ? 'failed'
      : 'stopped';
    const truncatedSource = dl.source && dl.source.length > 60
      ? dl.source.substring(0, 57) + '...'
      : (dl.source || '');
    const canCancel = ['Pending', 'Running'].includes(dl.status);
    return `
      <div class="download-item" onclick="this.classList.toggle('expanded')">
        <div class="download-item-summary">
          <div class="download-item-info">
            <span class="status-dot ${statusClass}"></span>
            <span class="name">${escapeHtml(truncatedSource)}</span>
            <span class="status-label">${escapeHtml(dl.dest_folder || '')}</span>
            <span class="status-label">${escapeHtml(dl.status || '')}</span>
            <span class="status-label">${formatDate(dl.started_at)}</span>
          </div>
          <div class="card-actions">
            ${canCancel
              ? `<button class="danger" onclick="event.stopPropagation(); window.cancelDownload('${escapeHtml(dl.workflow_name)}')">Cancel</button>`
              : ''
            }
          </div>
        </div>
        <div class="download-item-detail">
          <div class="download-detail-row"><span class="meta-label">Source:</span> <span class="meta-value">${escapeHtml(dl.source || '')}</span></div>
          ${dl.error ? `<div class="download-detail-row download-error"><span class="meta-label">Error:</span> <span class="meta-value">${escapeHtml(dl.error)}</span></div>` : ''}
        </div>
      </div>
    `;
  }).join('');
}

window.submitDownload = async function() {
  const source = document.getElementById('download-source').value.trim();
  const destFolder = document.getElementById('download-dest').value;
  const filename = document.getElementById('download-filename').value.trim();
  if (!source) { showError('Source is required'); return; }
  const body = { source, dest_folder: destFolder };
  if (filename) body.filename = filename;
  try {
    await api('/models/downloads', { method: 'POST', body: JSON.stringify(body) });
    document.getElementById('download-source').value = '';
    document.getElementById('download-filename').value = '';
    refreshModels();
  } catch (err) {
    showError(err.message);
  }
};

window.cancelDownload = async function(workflowName) {
  if (!confirm('Cancel this download?')) return;
  try {
    await api(`/models/downloads/${encodeURIComponent(workflowName)}/cancel`, { method: 'POST' });
    await refreshModels();
  } catch (err) {
    showError(err.message);
  }
};

// ── Production input image upload ──

function setupInputImageUpload() {
  const zone = document.getElementById('input-image-upload-zone');
  const fileInput = document.getElementById('input-image-file');
  if (!zone || !fileInput) return;

  zone.addEventListener('dragover', (e) => {
    e.preventDefault();
    zone.classList.add('drag-over');
  });

  zone.addEventListener('dragleave', () => {
    zone.classList.remove('drag-over');
  });

  zone.addEventListener('drop', (e) => {
    e.preventDefault();
    zone.classList.remove('drag-over');
    const files = Array.from(e.dataTransfer.files).filter(f => f.type.startsWith('image/'));
    if (files.length) uploadInputImages(files);
  });

  fileInput.addEventListener('change', () => {
    const files = Array.from(fileInput.files);
    if (files.length) uploadInputImages(files);
    fileInput.value = '';
  });
}

async function uploadInputImages(files) {
  const progressEl = document.getElementById('input-image-progress');
  const fillEl = document.getElementById('input-image-progress-fill');
  const textEl = document.getElementById('input-image-progress-text');
  const resultEl = document.getElementById('input-image-result');
  progressEl.hidden = false;
  resultEl.innerHTML = '';

  const uploaded = [];
  for (let i = 0; i < files.length; i++) {
    const file = files[i];
    const pct = Math.round((i / files.length) * 100);
    fillEl.style.width = pct + '%';
    textEl.textContent = `Uploading ${i + 1}/${files.length}...`;

    try {
      const form = new FormData();
      form.append('image', file);
      const res = await fetch('/api/input-images/upload', { method: 'POST', body: form });
      if (!res.ok) {
        const err = await res.json().catch(() => ({}));
        throw new Error(err.error || `Upload failed: ${res.status}`);
      }
      const data = await res.json();
      uploaded.push(data.filename || file.name);
    } catch (err) {
      showError(`Failed to upload ${file.name}: ${err.message}`);
    }
  }

  fillEl.style.width = '100%';
  textEl.textContent = 'Done';
  setTimeout(() => { progressEl.hidden = true; }, 1500);

  if (uploaded.length) {
    resultEl.innerHTML = `<div class="help-text" style="margin-top: 0.5rem;">
      Uploaded: ${uploaded.map(n => `<code>${escapeHtml(n)}</code>`).join(', ')}
    </div>`;
  }
}

// ── LoRA file upload ──

function setupLoRAUpload() {
  const zone = document.getElementById('lora-upload-zone');
  const fileInput = document.getElementById('lora-upload-file');
  if (!zone || !fileInput) return;

  zone.addEventListener('dragover', e => { e.preventDefault(); zone.classList.add('drag-over'); });
  zone.addEventListener('dragleave', () => zone.classList.remove('drag-over'));
  zone.addEventListener('drop', e => {
    e.preventDefault();
    zone.classList.remove('drag-over');
    const files = Array.from(e.dataTransfer.files);
    if (files.length) uploadLoRAFiles(files);
  });

  fileInput.addEventListener('change', () => {
    const files = Array.from(fileInput.files);
    if (files.length) uploadLoRAFiles(files);
    fileInput.value = '';
  });
}

async function uploadLoRAFiles(files) {
  const progressEl = document.getElementById('lora-upload-progress');
  const fillEl = document.getElementById('lora-upload-progress-fill');
  const textEl = document.getElementById('lora-upload-progress-text');
  const resultEl = document.getElementById('lora-upload-result');
  progressEl.hidden = false;
  resultEl.innerHTML = '';

  const uploaded = [];
  for (let i = 0; i < files.length; i++) {
    const file = files[i];
    textEl.textContent = `Uploading ${file.name} (${i + 1}/${files.length})...`;

    try {
      const result = await new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();
        xhr.open('POST', '/api/loras/upload');
        xhr.upload.addEventListener('progress', (e) => {
          if (e.lengthComputable) {
            const pct = Math.round((e.loaded / e.total) * 100);
            fillEl.style.width = pct + '%';
            const loadedMB = (e.loaded / (1024 * 1024)).toFixed(1);
            const totalMB = (e.total / (1024 * 1024)).toFixed(1);
            textEl.textContent = `Uploading ${file.name} — ${loadedMB} / ${totalMB} MB (${pct}%)`;
          }
        });
        xhr.addEventListener('load', () => {
          if (xhr.status >= 200 && xhr.status < 300) {
            try { resolve(JSON.parse(xhr.responseText)); }
            catch { resolve({ filename: file.name }); }
          } else {
            let msg = `Upload failed: ${xhr.status}`;
            try { msg = JSON.parse(xhr.responseText).error || msg; } catch {}
            reject(new Error(msg));
          }
        });
        xhr.addEventListener('error', () => reject(new Error(`Upload failed for ${file.name}`)));
        xhr.addEventListener('abort', () => reject(new Error(`Upload aborted for ${file.name}`)));
        const form = new FormData();
        form.append('file', file);
        xhr.send(form);
      });
      const sizeMB = result.size_mb ? ` (${result.size_mb.toFixed(1)} MB)` : '';
      uploaded.push(`${result.filename}${sizeMB}`);
    } catch (err) {
      showError(`Failed to upload ${file.name}: ${err.message}`);
    }
  }

  fillEl.style.width = '100%';
  textEl.textContent = 'Done';
  setTimeout(() => { progressEl.hidden = true; }, 2000);

  if (uploaded.length) {
    resultEl.innerHTML = `<div class="help-text" style="margin-top: 0.5rem;">
      Uploaded: ${uploaded.map(n => `<code>${escapeHtml(n)}</code>`).join(', ')}
    </div>`;
    // Refresh models list to show the new LoRA in the installed models section
    refreshModels();
  }
}

// Set up upload handlers when models tab is first shown
let modelsUploadInitialized = false;
function initModelsUploads() {
  if (modelsUploadInitialized) return;
  modelsUploadInitialized = true;
  setupInputImageUpload();
  setupLoRAUpload();
}

// ── Refresh logic ──

function getActiveTab() {
  const active = document.querySelector('.tab-btn.active');
  return active ? active.dataset.tab : 'instances';
}

async function refreshActiveTab() {
  const tab = getActiveTab();
  switch (tab) {
    case 'instances':
      await refreshInstances();
      break;
    case 'datasets':
      // Don't auto-refresh dataset detail view — presigned URLs cause
      // all images to reload. Only refresh the dataset list.
      if (!currentDatasetId) {
        await refreshDatasets();
      }
      break;
    case 'models':
      await refreshModels();
      initModelsUploads();
      break;
    case 'lora-training':
      await refreshLoRATraining();
      break;
    case 'workflows':
      await refreshWorkflows();
      break;
    case 'mcp':
      initMcpTab();
      break;
  }
}

window.manualRefresh = async function() {
  const btn = document.getElementById('refresh-btn');
  btn.disabled = true;
  btn.textContent = 'Refreshing...';
  try {
    await refreshActiveTab();
  } finally {
    btn.disabled = false;
    btn.textContent = 'Refresh';
  }
};

// ── Commit SHA ──

document.getElementById('commit-sha').textContent = __COMMIT_SHA__;

// ── MCP tab ──

function initMcpTab() {
  const mcpUrl = window.location.origin + '/mcp';

  document.getElementById('mcp-url').textContent = mcpUrl;

  document.getElementById('mcp-config-desktop').textContent = JSON.stringify({
    mcpServers: {
      "comfyui-platform": {
        url: mcpUrl
      }
    }
  }, null, 2);

  document.getElementById('mcp-config-code').textContent =
    `claude mcp add comfyui-platform --transport sse ${mcpUrl}`;
}

window.copyMcpUrl = function() {
  copyToClipboard(window.location.origin + '/mcp');
};

window.copyMcpDesktopConfig = function() {
  copyToClipboard(document.getElementById('mcp-config-desktop').textContent);
};

window.copyMcpCodeConfig = function() {
  copyToClipboard(document.getElementById('mcp-config-code').textContent);
};

// ── Workflows tab ──

let selectedWorkflow = null;
let selectedWorkflowMeta = null;
let workflowApiMode = 'openai';

async function refreshWorkflows() {
  try {
    const [endpoints, pools] = await Promise.all([
      api('/endpoints'),
      api('/dispatcher/pools'),
    ]);
    renderPoolStatus(pools);
    renderWorkflowsList(endpoints, pools);
  } catch (err) {
    showError(err.message);
  }
}

function renderPoolStatus(pools) {
  const el = document.getElementById('workflows-pool-status');
  if (!pools.length) {
    el.innerHTML = '<span class="pool-badge pool-offline">No pools configured</span>';
    return;
  }
  el.innerHTML = pools.map(pool => {
    const cls = pool.status === 'ready' ? 'pool-ready'
      : pool.status === 'scaling' ? 'pool-scaling' : 'pool-offline';
    const label = pool.status === 'ready' ? `${pool.ready_replicas} pod${pool.ready_replicas !== 1 ? 's' : ''} ready`
      : pool.status === 'scaling' ? 'scaling up...' : 'offline';
    return `<span class="pool-badge ${cls}">Pool ${escapeHtml(pool.name)}: ${label}</span>`;
  }).join(' ');
}

function renderWorkflowsList(endpoints, pools) {
  const el = document.getElementById('workflows-list');
  if (!endpoints.length) {
    el.innerHTML = '<div class="empty">No workflows deployed</div>';
    return;
  }
  el.innerHTML = endpoints.map(ep => `
    <div class="card workflow-card ${selectedWorkflow === ep.name ? 'selected' : ''}"
         onclick="window.selectWorkflow('${escapeHtml(ep.name)}')">
      <div class="workflow-card-name">${escapeHtml(ep.name)}</div>
      <div class="workflow-card-url">
        <a class="endpoint-link" href="${escapeHtml(ep.url)}" target="_blank" onclick="event.stopPropagation()">${escapeHtml(ep.url)}</a>
      </div>
    </div>
  `).join('');
}

window.selectWorkflow = async function(name) {
  selectedWorkflow = name;
  document.getElementById('workflow-test-panel').hidden = false;
  document.getElementById('workflow-test-title').textContent = name;
  document.getElementById('workflow-result').hidden = true;
  document.getElementById('workflow-error').hidden = true;
  document.getElementById('workflow-timing').textContent = '';

  // Highlight selected card
  document.querySelectorAll('.workflow-card').forEach(el => {
    el.classList.toggle('selected', el.querySelector('.workflow-card-name').textContent === name);
  });

  // Fetch metadata and build form
  try {
    selectedWorkflowMeta = await api(`/dispatcher/workflow/${encodeURIComponent(name)}/meta`);
    buildOpenAIForm(selectedWorkflowMeta);
    buildNativeTemplate(selectedWorkflowMeta);
  } catch {
    // No metadata — show basic form
    selectedWorkflowMeta = null;
    buildOpenAIForm(null);
    buildNativeTemplate(null);
  }
};

function buildOpenAIForm(meta) {
  const el = document.getElementById('workflow-form-openai');
  let html = '';

  html += `<div class="form-group">
    <label>Prompt</label>
    <textarea id="wf-prompt" rows="3" placeholder="Describe the image..."></textarea>
  </div>`;

  if (meta && meta.negative_prompt) {
    html += `<div class="form-group">
      <label>Negative Prompt</label>
      <textarea id="wf-negative-prompt" rows="2" placeholder="What to avoid..."></textarea>
    </div>`;
  }

  if (meta && meta.image) {
    html += `<div class="form-group">
      <label>Image (required for edit workflows)</label>
      <input type="file" id="wf-image" accept="image/*">
    </div>`;
  }

  html += '<div class="form-row">';
  if (meta && meta.size) {
    html += `<div class="form-group">
      <label>Width</label>
      <input type="number" id="wf-width" value="512" step="64">
    </div>
    <div class="form-group">
      <label>Height</label>
      <input type="number" id="wf-height" value="512" step="64">
    </div>`;
  }

  if (meta && meta.quality_presets) {
    const presets = Object.keys(meta.quality_presets);
    html += `<div class="form-group">
      <label>Quality</label>
      <select id="wf-quality">
        ${presets.map(p => `<option value="${escapeHtml(p)}">${escapeHtml(p)}</option>`).join('')}
      </select>
    </div>`;
  }
  html += '</div>';

  // Extra fields from metadata
  if (meta && meta.extra) {
    const extraKeys = Object.keys(meta.extra);
    if (extraKeys.length) {
      html += '<details class="advanced-section"><summary>Advanced</summary><div class="form-row">';
      for (const key of extraKeys) {
        const isNum = ['steps', 'cfg', 'seed', 'width', 'height'].includes(key);
        html += `<div class="form-group">
          <label>${escapeHtml(key)}</label>
          <input type="${isNum ? 'number' : 'text'}" id="wf-extra-${escapeHtml(key)}" placeholder="${escapeHtml(key)}"
            ${key === 'seed' ? 'placeholder="random"' : ''}>
        </div>`;
      }
      html += '</div></details>';
    }
  }

  el.innerHTML = html;
}

function buildNativeTemplate(meta) {
  const el = document.getElementById('native-json');
  el.value = JSON.stringify({ inputs: {} }, null, 2);
}

window.setApiMode = function(mode) {
  workflowApiMode = mode;
  document.querySelectorAll('.api-toggle .toggle-btn').forEach(btn => {
    btn.classList.toggle('active', btn.dataset.mode === mode);
  });
  document.getElementById('workflow-form-openai').hidden = mode !== 'openai';
  document.getElementById('workflow-form-native').hidden = mode !== 'native';
};

window.submitWorkflowTest = async function() {
  if (!selectedWorkflow) return;

  const btn = document.getElementById('workflow-submit-btn');
  const timingEl = document.getElementById('workflow-timing');
  const resultEl = document.getElementById('workflow-result');
  const errorEl = document.getElementById('workflow-error');
  const imageEl = document.getElementById('workflow-result-image');

  btn.disabled = true;
  btn.textContent = 'Generating...';
  timingEl.textContent = '';
  resultEl.hidden = true;
  errorEl.hidden = true;

  const startTime = performance.now();

  try {
    let reqBody, respData;

    if (workflowApiMode === 'openai') {
      const isEdit = selectedWorkflowMeta && selectedWorkflowMeta.image;
      const fileInput = document.getElementById('wf-image');

      if (isEdit && fileInput && fileInput.files.length > 0) {
        // Multipart edit request
        const form = new FormData();
        form.append('model', selectedWorkflow);
        form.append('prompt', document.getElementById('wf-prompt').value);
        form.append('image', fileInput.files[0]);
        form.append('response_format', 'url');
        const widthEl = document.getElementById('wf-width');
        const heightEl = document.getElementById('wf-height');
        if (widthEl && heightEl) {
          form.append('size', `${widthEl.value}x${heightEl.value}`);
        }

        reqBody = { model: selectedWorkflow, prompt: document.getElementById('wf-prompt').value, type: 'edit' };

        const res = await fetch('/api/dispatcher/edit', { method: 'POST', body: form });
        if (!res.ok) {
          const err = await res.json().catch(() => ({}));
          throw new Error(err.error || `Request failed: ${res.status}`);
        }
        respData = await res.json();
      } else {
        // JSON generation request
        reqBody = {
          model: selectedWorkflow,
          prompt: document.getElementById('wf-prompt').value,
          response_format: 'url',
        };

        const negEl = document.getElementById('wf-negative-prompt');
        if (negEl && negEl.value) reqBody.negative_prompt = negEl.value;

        const widthEl = document.getElementById('wf-width');
        const heightEl = document.getElementById('wf-height');
        if (widthEl && heightEl) {
          reqBody.size = `${widthEl.value}x${heightEl.value}`;
        }

        const qualEl = document.getElementById('wf-quality');
        if (qualEl) reqBody.quality = qualEl.value;

        // Collect extra fields
        const extraBody = {};
        if (selectedWorkflowMeta && selectedWorkflowMeta.extra) {
          for (const key of Object.keys(selectedWorkflowMeta.extra)) {
            const el = document.getElementById(`wf-extra-${key}`);
            if (el && el.value) {
              extraBody[key] = isNaN(Number(el.value)) ? el.value : Number(el.value);
            }
          }
        }
        if (Object.keys(extraBody).length) reqBody.extra_body = extraBody;

        respData = await api('/dispatcher/generate', {
          method: 'POST',
          body: JSON.stringify(reqBody),
        });
      }
    } else {
      // Native mode
      const jsonStr = document.getElementById('native-json').value;
      reqBody = JSON.parse(jsonStr);

      const proxyRes = await fetch('/api' + `/dispatcher/generate`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          model: selectedWorkflow,
          prompt: reqBody.inputs?.prompt || 'test',
          response_format: 'url',
        }),
      });
      if (!proxyRes.ok) {
        const err = await proxyRes.json().catch(() => ({}));
        throw new Error(err.error || `Request failed: ${proxyRes.status}`);
      }
      respData = await proxyRes.json();
    }

    const elapsed = ((performance.now() - startTime) / 1000).toFixed(1);
    timingEl.textContent = `${elapsed}s`;

    // Display result
    resultEl.hidden = false;
    if (respData.data && respData.data.length > 0) {
      const img = respData.data[0];
      if (img.url) {
        imageEl.innerHTML = `<a href="${escapeHtml(img.url)}" target="_blank"><img src="${escapeHtml(img.url)}" alt="Generated image"></a>`;
      } else if (img.b64_json) {
        imageEl.innerHTML = `<img src="data:image/png;base64,${img.b64_json}" alt="Generated image">`;
      }
    } else {
      imageEl.innerHTML = '<div class="empty">No image in response</div>';
    }

    document.getElementById('workflow-response-json').textContent = JSON.stringify(respData, null, 2);
    document.getElementById('workflow-request-json').textContent = JSON.stringify(reqBody, null, 2);
  } catch (err) {
    errorEl.textContent = err.message;
    errorEl.hidden = false;
  } finally {
    btn.disabled = false;
    btn.textContent = 'Generate';
  }
};

// ── Init ──

initTabFromHash();
setInterval(refreshActiveTab, 5000);
