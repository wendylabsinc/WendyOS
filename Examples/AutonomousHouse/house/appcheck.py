"""Bounded JavaScript smoke checks, without filesystem or network bindings."""
from html.parser import HTMLParser
import json

import quickjs


class Scripts(HTMLParser):
    def __init__(self):
        super().__init__()
        self.scripts, self.ids, self.current = [], [], None

    def handle_starttag(self, tag, attributes):
        attrs = dict(attributes)
        if "id" in attrs:
            self.ids.append(attrs["id"])
        if tag == "script":
            if "src" in attrs:
                raise ValueError("External scripts are unavailable. Use plain DOM or Canvas APIs.")
            if attrs.get("type", "") not in ("", "text/javascript", "application/javascript"):
                raise ValueError("Use ordinary inline JavaScript scripts.")
            self.current = ""

    def handle_data(self, data):
        if self.current is not None:
            self.current += data

    def handle_endtag(self, tag):
        if tag == "script" and self.current is not None:
            self.scripts.append(self.current)
            self.current = None


DOM = r"""
(() => {
const listeners = {}, nodes = {}, timers = [];
function node() {
  return {width:600,height:300,clientWidth:600,clientHeight:300,style:{},dataset:{},
    appendChild(){},append(){},replaceChildren(){},setAttribute(){},
    addEventListener(){},getContext(){return canvas},classList:{add(){},remove(){},toggle(){}}};
}
const canvas = new Proxy({}, {get(object,key){return (...args)=>{
  for(const arg of args)if(typeof arg==='number'&&!Number.isFinite(arg))throw Error('Non-finite canvas coordinate');
  if(key==='measureText')return {width:20};
}},set(){return true}});
globalThis.window = globalThis;
globalThis.document = {getElementById(id){return nodes[id]||null},
  querySelector(selector){return selector.startsWith('#')?nodes[selector.slice(1)]||null:Object.values(nodes)[0]||node()},
  querySelectorAll(){return Object.values(nodes)},createElement(){return node()},body:node(),
  addEventListener(name,fn){(listeners[name]??=[]).push(fn)}};
function addEventListener(name,fn){(listeners[name]??=[]).push(fn)}
function setInterval(fn){timers.push(fn);return timers.length}
function setTimeout(fn){timers.push(fn);return timers.length}
function requestAnimationFrame(fn){timers.push(fn);return timers.length}
function clearInterval(){} function clearTimeout(){}
Object.assign(globalThis,{addEventListener,setInterval,setTimeout,requestAnimationFrame,clearInterval,clearTimeout,
  console:{log(){},warn(){},error(){}},devicePixelRatio:1,innerWidth:600,innerHeight:300,
  __wendyInit(ids){for(const id of ids)nodes[id]=node()},
  __wendyLoad(){for(const name of ['load','DOMContentLoaded'])for(const fn of listeners[name]||[])fn({})},
  __wendyState(state){for(const fn of listeners.message||[])fn({data:{type:'house-state',state}})},
  __wendyTimers(){for(const fn of timers.slice(0,10))fn(0)}});
})();
"""


def validate(source, state):
    if not isinstance(source, str) or not 1 <= len(source.encode()) <= 65536:
        raise ValueError("App HTML must be 1..65536 bytes")
    parsed = Scripts()
    parsed.feed(source)
    if parsed.current is not None:
        raise ValueError("Unclosed script tag")
    # QuickJS evaluates JavaScript in a separate VM, not Python eval/exec.
    # No host functions, file access or network bindings are registered.
    runtime = quickjs.Context()
    runtime.set_memory_limit(16 * 1024 * 1024)
    runtime.set_max_stack_size(512 * 1024)
    runtime.set_time_limit(.25)
    try:
        runtime.eval(DOM)
        runtime.eval("__wendyInit(" + json.dumps(parsed.ids) + ");")
        for script in parsed.scripts:
            runtime.eval(script)
        runtime.eval("__wendyLoad();")
        for sensors in [state["sensors"], {"solar_watts": 0, "house_load_watts": 500, "living_room_temperature_c": 22}]:
            sample = dict(state, sensors=sensors)
            runtime.eval("__wendyState(" + json.dumps(sample) + ");")
        runtime.eval("__wendyTimers();")
    except quickjs.JSException as error:
        hint = " Remove // comments: they consume the rest of a one-line script." if any("//" in s and "\n" not in s for s in parsed.scripts) else ""
        raise ValueError("App JavaScript check failed: " + str(error)[:1200] + hint) from error
    return {"javascript": "passed", "state_samples": 2, "visual_rendering": "not_checked"}
