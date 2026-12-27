// Sends one write through a proxy that cuts the connection (TestCutWrite in
// connection_test.go) and prints what came of it.
import { apiFetch, connection } from "./connection.gen.ts";

const states: string[] = [];
connection.subscribe((s) => states.push(s));
const res = await apiFetch(`${process.argv[2]}/api/games`, { method: "POST", body: "{}" });
console.log(JSON.stringify({ status: res.status, body: await res.text(), states }));
