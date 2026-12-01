"use strict";

const $ = (id) => document.getElementById(id);
const groups = [
  { key: "takes", label: "Записи слова", hint: "Одно и то же слово по одному разу в каждом файле. Минимум три записи с короткой паузой по обе стороны.", clips: 24, seconds: 5, record: 4 },
  { key: "ambient", label: "Фон комнаты", hint: "Запишите комнату, в которой будет работать колонка.", clips: 8, seconds: 45, record: 12 },
  { key: "speech", label: "Обычная речь", hint: "Добавьте разговор без слова активации, включая похожие слова.", clips: 8, seconds: 60, record: 20 },
  { key: "noise", label: "Телевизор и другие звуки", hint: "Добавьте характерный шум без слова активации.", clips: 8, seconds: 120, record: 25 },
  { key: "falseHits", label: "Ложные срабатывания", hint: "Загрузите записи, на которых старая модель ошиблась.", clips: 12, seconds: 8, record: 6 },
];
const trainingStages = { embed: "Извлечение признаков", train: "Обучение", calibrate: "Проверка и настройка порога" };
const local = new URLSearchParams(location.search).has("local");
const availableMic = Boolean(navigator.mediaDevices?.getUserMedia && window.MediaRecorder);
const RATE = 16000;
let decoder, worker, mic, audio, playbackURL, model, modelName, downloadURL, pending = 0, installing = false;

$("station-link").hidden = local;
$("install").hidden = local;
$("desktop").hidden = local || availableMic;
$("mic-note").hidden = availableMic;

function show(message = "", error = false) {
  $("status").textContent = message;
  $("status").classList.toggle("error", error);
}

function updateControls() {
  const negative = groups.slice(1, 4).some((g) => g.records.reduce((sum, c) => sum + c.samples, 0) >= RATE);
  const busy = Boolean(worker || mic || pending);
  $("train").disabled = busy || !$("word").value.trim() || groups[0].records.length < 3 || !negative;
  $("word").disabled = Boolean(worker);
  $("thorough").disabled = Boolean(worker);
  $("cancel").hidden = !worker;
  $("install").disabled = !model || installing || Boolean(worker);
  $("dataset").disabled = busy || !groups.some((g) => g.records.length > 0);
  document.querySelectorAll("[data-model-export]").forEach((button) => { button.disabled = busy || !model; });
  for (const g of groups) {
    g.upload.disabled = busy || g.records.length >= g.clips;
    g.recordButton.disabled = busy && mic?.group !== g || g.records.length >= g.clips;
    g.recordButton.textContent = mic?.group === g ? (mic.recorder ? "Остановить" : "Подключение…") : "Записать";
    for (const button of g.list.querySelectorAll("button[data-remove]")) button.disabled = busy;
  }
}

function pcmWav(bytes) {
  const header = new Uint8Array(44);
  const view = new DataView(header.buffer);
  const ascii = (offset, text) => header.set(new TextEncoder().encode(text), offset);
  ascii(0, "RIFF");
  view.setUint32(4, bytes.length + 36, true);
  ascii(8, "WAVEfmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true);
  view.setUint16(22, 1, true);
  view.setUint32(24, RATE, true);
  view.setUint32(28, RATE * 2, true);
  view.setUint16(32, 2, true);
  view.setUint16(34, 16, true);
  ascii(36, "data");
  view.setUint32(40, bytes.length, true);
  return new Blob([header, bytes], { type: "audio/wav" });
}

function play(bytes) {
  audio?.pause();
  if (playbackURL) URL.revokeObjectURL(playbackURL);
  playbackURL = URL.createObjectURL(pcmWav(bytes));
  audio = new Audio(playbackURL);
  audio.play().catch(() => show("Не удалось воспроизвести запись", true));
}

function renderRecords(group) {
  group.list.replaceChildren();
  group.records.forEach((record, index) => {
    const item = document.createElement("li");
    item.textContent = `${record.name} · ${(record.samples / RATE).toFixed(1)} с`;
    if (record.clipped) item.append(" · есть перегрузка");
    const listen = document.createElement("button");
    listen.type = "button";
    listen.textContent = "Слушать";
    listen.onclick = () => play(record.pcm);
    const remove = document.createElement("button");
    remove.type = "button";
    remove.textContent = "Убрать";
    remove.dataset.remove = "";
    remove.onclick = () => {
      group.records.splice(index, 1);
      renderRecords(group);
      updateControls();
    };
    item.append(" ", listen, remove);
    group.list.append(item);
  });
}

async function addClip(group, blob, name) {
  if (group.records.length >= group.clips) throw new Error("Достигнут лимит записей в группе");
  if (blob.size > 32 * 1024 * 1024) throw new Error("Один файл должен быть меньше 32 МБ");
  decoder ??= new OfflineAudioContext(1, 1, RATE);
  const decoded = await decoder.decodeAudioData(await blob.arrayBuffer());
  const samples = decoded.length;
  const total = group.records.reduce((sum, c) => sum + c.samples, 0);
  if (samples < RATE * .15 || samples > group.seconds * RATE) {
    throw new Error(`Длительность записи должна быть от 0,15 до ${group.seconds} с`);
  }
  if (!["takes", "falseHits"].includes(group.key) && total + samples > group.seconds * RATE) {
    throw new Error(`Общая длительность этой группы должна быть до ${group.seconds} с`);
  }
  const channels = Array.from({ length: decoded.numberOfChannels }, (_, i) => decoded.getChannelData(i));
  const pcm = new Uint8Array(samples * 2);
  const view = new DataView(pcm.buffer);
  let nearLimit = 0;
  for (let i = 0; i < samples; i++) {
    let value = 0;
    for (const channel of channels) value += channel[i];
    value /= channels.length;
    if (Math.abs(value) >= .999) nearLimit++;
    view.setInt16(2 * i, Math.max(-32768, Math.min(32767, Math.round(value * 32768))), true);
  }
  group.records.push({ name, pcm, samples, clipped: nearLimit > samples / 100 });
  renderRecords(group);
}

async function record(group) {
  if (mic?.group === group && mic.recorder?.state === "recording") {
    mic.recorder.stop();
    return;
  }
  if (mic) return;
  mic = { group };
  updateControls();
  let stream;
  try {
    stream = await navigator.mediaDevices.getUserMedia({
      audio: { echoCancellation: false, noiseSuppression: false, autoGainControl: false, channelCount: 1 },
    });
    const recorder = new MediaRecorder(stream);
    mic.recorder = recorder;
    const chunks = [];
    recorder.ondataavailable = (event) => { if (event.data.size) chunks.push(event.data); };
    recorder.start();
    const timer = setTimeout(() => { if (recorder.state === "recording") recorder.stop(); }, group.record * 1000);
    show("Идёт запись…");
    updateControls();
    const blob = await new Promise((resolve, reject) => {
      recorder.onstop = () => resolve(new Blob(chunks, { type: recorder.mimeType }));
      recorder.onerror = (event) => reject(event.error ?? new Error("Ошибка микрофона"));
    }).finally(() => clearTimeout(timer));
    await addClip(group, blob, `Микрофон ${group.records.length + 1}`);
    show();
  } catch (error) {
    show(error instanceof Error ? error.message : String(error), true);
  } finally {
    stream?.getTracks().forEach((track) => track.stop());
    mic = null;
    updateControls();
  }
}

for (const group of groups) {
  const field = document.createElement("fieldset");
  field.innerHTML = `<legend>${group.label}</legend><p class="subtle">${group.hint}</p>
    <div class="actions"><input type="file" multiple accept="audio/*,.wav,.m4a,.ogg,.webm"><button type="button">Записать</button></div>
    <ul class="clips"></ul>`;
  group.records = [];
  group.list = field.querySelector("ul");
  group.upload = field.querySelector("input");
  group.upload.setAttribute("aria-label", `Загрузить: ${group.label.toLowerCase()}`);
  group.recordButton = field.querySelector("button");
  group.recordButton.hidden = !availableMic;
  group.recordButton.onclick = () => record(group);
  group.upload.onchange = async () => {
    const files = [...group.upload.files];
    group.upload.value = "";
    const errors = [];
    pending++;
    updateControls();
    for (const file of files) {
      try { await addClip(group, file, file.name); }
      catch (error) { errors.push(`${file.name}: ${error instanceof Error ? error.message : String(error)}`); }
    }
    pending--;
    show(errors.join(" · "), errors.length > 0);
    updateControls();
  };
  $("groups").append(field);
}

function finishWorker() {
  worker?.terminate();
  worker = null;
  $("progress").hidden = true;
  $("progress-label").textContent = "";
  updateControls();
}

function displayModel(json) {
  const parsed = JSON.parse(json);
  model = json;
  modelName = parsed.name.replace(/[\\/:*?"<>|]/g, "_");
  if (downloadURL) URL.revokeObjectURL(downloadURL);
  downloadURL = URL.createObjectURL(new Blob([json], { type: "application/json" }));
  $("download").href = downloadURL;
  $("download").download = `${modelName}.json`;
  $("metrics").replaceChildren();
  for (const [label, value] of [
    ["Порог", `${Math.round(parsed.threshold * 100)}%`],
    ["Узнаёт в проверке", `${Math.round(parsed.recall * 100)}%`],
    ["Ложные срабатывания", `≈ ${parsed.false_per_h.toFixed(1)} в час`],
    ["Фон в проверке", `${Math.round(parsed.eval_hours * 60)} мин`],
  ]) {
    const metric = document.createElement("div");
    const term = document.createElement("dt");
    const amount = document.createElement("dd");
    term.textContent = label;
    amount.textContent = value;
    metric.append(term, amount);
    $("metrics").append(metric);
  }
  $("notes").replaceChildren();
  for (const message of parsed.notes ?? []) {
    const note = document.createElement("li");
    note.textContent = message;
    $("notes").append(note);
  }
  $("results").hidden = false;
  show("Модель готова");
}

function launchWorker(request, transfer = []) {
  try {
    worker = new Worker("worker.js");
    worker.onerror = (event) => {
      finishWorker();
      show(event.message || "Модуль обучения завершился с ошибкой", true);
    };
    worker.onmessage = ({ data }) => {
      if (data.kind === "progress") {
        $("progress").value = data.progress;
        $("progress-label").textContent = trainingStages[data.value] ?? data.value;
        return;
      }
      if (data.kind === "model") {
        try { displayModel(data.value); }
        catch (error) { show(error.message, true); }
      }
      if (data.kind === "file") {
        const filename = data.progress === "wakeword" ? modelName : "athena-wake";
        downloadBlob(new Blob([data.value], { type: "application/octet-stream" }), `${filename}.${data.progress}`);
        show("Экспорт готов");
      }
      if (data.kind === "error") show(data.value, true);
      finishWorker();
    };
    $("progress").hidden = false;
    $("progress").value = 0;
    $("progress-label").textContent = "Загрузка модуля";
    show();
    updateControls();
    worker.postMessage(request, transfer);
  } catch (error) {
    finishWorker();
    show(error instanceof Error ? error.message : String(error), true);
  }
}

$("word").oninput = updateControls;
$("train").onclick = () => {
  if ($("train").disabled) return;
  const dataset = { name: $("word").value.trim(), thorough: $("thorough").checked };
  const transfer = [];
  for (const group of groups) {
    dataset[group.key] = group.records.map((record) => {
      const bytes = record.pcm.slice();
      transfer.push(bytes.buffer);
      return bytes;
    });
  }
  launchWorker({ kind: "train", dataset }, transfer);
};

document.querySelectorAll("[data-model-export]").forEach((button) => {
  button.onclick = () => launchWorker({ kind: "export", model, format: button.dataset.modelExport });
});

$("cancel").onclick = () => {
  finishWorker();
  show("Обучение отменено. Записи остались в браузере.");
};

const crcTable = Uint32Array.from({ length: 256 }, (_, i) => {
  let crc = i;
  for (let j = 0; j < 8; j++) crc = (crc >>> 1) ^ (crc & 1 ? 0xedb88320 : 0);
  return crc;
});

function downloadBlob(blob, filename) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1500);
}

async function zipFiles(files) {
  const parts = [], central = [];
  let offset = 0, centralSize = 0;
  const encoder = new TextEncoder();
  for (const { name, blob } of files) {
    const path = encoder.encode(name);
    const bytes = new Uint8Array(await blob.arrayBuffer());
    let crc = 0xffffffff;
    for (const value of bytes) crc = (crc >>> 8) ^ crcTable[(crc ^ value) & 255];
    crc = (crc ^ 0xffffffff) >>> 0;
    const local = new DataView(new ArrayBuffer(30));
    local.setUint32(0, 0x04034b50, true);
    local.setUint16(4, 20, true);
    local.setUint16(12, 33, true);
    for (const [position, value] of [[14, crc], [18, bytes.length], [22, bytes.length]]) local.setUint32(position, value, true);
    local.setUint16(26, path.length, true);
    parts.push(local.buffer, path, blob);
    const entry = new DataView(new ArrayBuffer(46));
    entry.setUint32(0, 0x02014b50, true);
    entry.setUint16(4, 20, true);
    entry.setUint16(6, 20, true);
    entry.setUint16(14, 33, true);
    for (const [position, value] of [[16, crc], [20, bytes.length], [24, bytes.length], [42, offset]]) entry.setUint32(position, value, true);
    entry.setUint16(28, path.length, true);
    central.push(entry.buffer, path);
    centralSize += entry.byteLength + path.length;
    offset += local.byteLength + path.length + bytes.length;
  }
  const end = new DataView(new ArrayBuffer(22));
  end.setUint32(0, 0x06054b50, true);
  end.setUint16(8, files.length, true);
  end.setUint16(10, files.length, true);
  end.setUint32(12, centralSize, true);
  end.setUint32(16, offset, true);
  return new Blob([...parts, ...central, end.buffer], { type: "application/zip" });
}

$("dataset").onclick = async () => {
  pending++;
  updateControls();
  try {
    const manifest = { name: $("word").value.trim(), sample_rate: RATE, clips: [] };
    const files = [];
    for (const group of groups) {
      group.records.forEach((record, index) => {
        const directory = group.key === "takes" ? "positive" : `negative/${group.key}`;
        const name = `${directory}/${String(index + 1).padStart(2, "0")}.wav`;
        files.push({ name, blob: pcmWav(record.pcm) });
        manifest.clips.push({ path: name, group: group.key, samples: record.samples });
      });
    }
    files.push({ name: "dataset.json", blob: new Blob([JSON.stringify(manifest, null, 2)]) });
    files.push({
      name: "README.txt",
      blob: new Blob([[
        "Записи для независимого обучения wake-слова. WAV PCM 16 кГц, моно.",
        "Папки positive и negative содержат целевое слово и фон соответственно.",
        "Для ESPHome microWakeWord обучите его собственную модель на этих данных.",
        "https://github.com/kahrendt/microWakeWord",
      ].join(String.fromCharCode(10))]),
    });
    downloadBlob(await zipFiles(files), "athena-wake-dataset.zip");
  } catch (error) {
    show(error instanceof Error ? error.message : String(error), true);
  } finally {
    pending--;
    updateControls();
  }
};

$("install").onclick = async () => {
  if (!model || installing) return;
  installing = true;
  updateControls();
  try {
    const upload = (path) => fetch(path, {
      method: "POST", body: model, headers: { "Content-Type": "application/json" },
    });
    let response = await upload("/api/models/import");
    if (response.status === 409) {
      if (!confirm("Слово с таким именем уже есть. Заменить его модель?")) {
        show("Установка отменена");
        return;
      }
      response = await upload("/api/models/import?replace=true");
    }
    const result = await response.json();
    if (!response.ok) throw new Error(result.error || "Не удалось установить модель");
    show(`Модель «${result.name}» добавлена на станцию`);
  } catch (error) {
    show(error instanceof Error ? error.message : String(error), true);
  } finally {
    installing = false;
    updateControls();
  }
};
updateControls();

async function loadStationRecordings(id) {
  pending++;
  updateControls();
  show("Загружаю записи со станции…");
  try {
    const response = await fetch("/api/words/" + encodeURIComponent(id) + "/training-audio");
    const data = await response.json();
    if (!response.ok) throw new Error(data.error || "Записи не удалось загрузить");
    $("word").value = data.name;
    for (const group of groups) {
      const clips = (data.clips[group.key] || []).slice(0, group.clips);
      for (const [index, clip] of clips.entries()) {
        const bytes = Uint8Array.from(atob(clip), (character) => character.charCodeAt(0));
        await addClip(group, new Blob([bytes], {type: "audio/wav"}), `${group.label} ${index + 1}`);
      }
    }
    show("Записи готовы. Нажми «Обучить». Расчёт пойдёт в браузере.");
  } catch (error) {
    show(error instanceof Error ? error.message : String(error), true);
  } finally {
    pending--;
    updateControls();
  }
}

const stationWord = new URLSearchParams(location.search).get("word");
if (!local && stationWord) void loadStationRecordings(stationWord);
