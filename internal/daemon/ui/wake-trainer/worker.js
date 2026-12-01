"use strict";

self.onmessage = async ({ data }) => {
  try {
    self.athenaWakeUpdate = (kind, value, progress) => {
      postMessage({ kind, value, progress }, kind === "file" ? [value.buffer] : []);
    };
    let ready;
    const started = new Promise((resolve) => { ready = resolve; });
    self.athenaWakeReady = ready;
    importScripts("wasm_exec.js");
    const go = new Go();
    const [module, negatives] = await Promise.all([
      fetch("trainer.wasm").then(async (response) => {
        if (!response.ok) throw new Error("Модуль обучения недоступен");
        return WebAssembly.instantiate(await response.arrayBuffer(), go.importObject);
      }),
      data.kind !== "export" && fetch("negatives.bin").then(async (response) => {
        if (!response.ok) throw new Error("Не удалось загрузить фоновые признаки");
        return new Uint8Array(await response.arrayBuffer());
      }),
    ]);
    go.run(module.instance).catch((error) => postMessage({ kind: "error", value: error.message }));
    await started;
    if (data.kind === "export") self.athenaExportWake(data.model, data.format);
    else self.athenaTrainWake(data.dataset, negatives);
  } catch (error) {
    postMessage({ kind: "error", value: error.message });
  }
};
