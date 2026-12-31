# 松果 CAM V2 复测证据 · b7885b2

2026-12-25 在 macOS ARM64 的隔离副本采集。见 [实现修改报告](./pinea-cam-v2-implementation-review.md) 和 [验证计划](./pinea-cam-v2-verification-plan.md)。此页保留测试计数、对照输出和复现脚本。原始测试日志可能包含临时路径及模拟请求，归档只收录无敏感内容的摘要。

## 版本与范围

- V2 仓库为 `/Users/admin/Downloads/agent-v2`。基线为 `2c4d9b4ca5d1fb634d1eeabe9f53f01a13216de1`，候选提交为 `b7885b27baa498c2cec67e1c844a7d1fc698a6e4`。用 `git archive` 导出，不复制未跟踪的账号、运行记录及二进制。
- Python 3.11.7、FastAPI 0.115.6、httpx 0.28.1、Pillow 12.2.0、PyYAML 6.0.3、Node 26.15.0、Go 1.26.4。复测时在独立临时依赖目录补入 opencv-python-headless 4.12.0.88 和 NumPy 2.2.6。
- 设备端第一轮缺少 cv2，唯一跳过为 `test_optional_cv2_detector_decodes_v1_v5_v7_v10`。复测用新的干净副本，该项实际执行并通过。该测试解码软件生成的二维码，实物屏幕清晰度仍需板测。

## 运行摘要

| 运行 | 用例数 | 通过 | 跳过 | 失败 | 耗时 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 设备端初测 | 200 | 199 | 1 | 0 | 45.650 秒 |
| 设备端补依赖后全量重跑 | 200 | 200 | 0 | 0 | 76.349 秒 |
| 主机端 | 56 | 56 | 0 | 0 | 19.392 秒 |

两次设备端运行覆盖同一组用例，不相加。按测试方法的模块名统计专项子集。

| 测试模块 | 本轮执行数 |
| --- | ---: |
| `test_v2_cli_executors.py` | 12 |
| `test_v2_core_control.py` | 14 |
| `test_v2_gateway_mcp.py` | 10 |
| `test_v2_protocols_and_acp.py` | 15 |
| `test_v2_ui_touchscreen.py` | 6 |
| `test_v2_web_companion.py` | 7 |
| **设备端专项合计** | **64** |
| `test_v2_host_bridge.py` | 9 |
| **主机端专项合计** | **9** |

契约常量复核为 13 个非终态、4 个终态、11 个设备工具、16 个控制端工具。Web 只有 1 段内联脚本，194,039 个字符，198,007 个 UTF-8 字节，提取内容与源码相同，`node --check` 退出码 0。

### Go 竞态测试

```text
?   	pinea-core/cmd/pinea-core	[no test files]
?   	pinea-core/cmd/pinea-gud	[no test files]
?   	pinea-core/cmd/pinea-win-display	[no test files]
ok  	pinea-core/internal/agent	1.844s
ok  	pinea-core/internal/auth	8.871s
ok  	pinea-core/internal/bthid	1.872s
ok  	pinea-core/internal/bus	1.746s
ok  	pinea-core/internal/config	1.790s
ok  	pinea-core/internal/crush	5.805s
ok  	pinea-core/internal/gud	1.764s
ok  	pinea-core/internal/llm	7.300s
ok  	pinea-core/internal/server	3.763s
ok  	pinea-core/internal/session	1.729s
ok  	pinea-core/internal/tools	2.086s
ok  	pinea-core/internal/windisplay	2.042s
```

### 构建和版本

| 样本 | SHA-256 |
| --- | --- |
| 审阅的 walkthrough.md | `24dd2fa079ea3ce4dd8664de81402d114074bfd81252d62f1c2884d0816f2cbc` |
| 两处相同的 V2 规格 | `7e794b306845e95ee2eb060e332d515f20d94d1e067af7054538a7d65981beb0` |
| V2 目录已有 GUD，和原文一致 | `d00fe0be643459c2d095b36c96eacd456d675c4f8d38fb8889614866b0916298` |
| 干净导出重建的 GUD，5,701,794 字节，静态 ARM64 ELF | `99cc23f5d86f0ad0e85eddadeb6d87985bbc7f203c63dbee7caba0dc72a2e946` |

现存 GUD 带有 `vcs.revision=2c4d9b4…`、`vcs.modified=true`。导出构建没有 Git 元数据。两者构建条件不同。未对板端文件做校验。

## C1–C11 补充场景

三次独立运行的标准输出逐字节一致。下列输出 SHA-256 为 `426d53f4226e79c1b47d2b6cb3d5b1243be5f72a1b1717c99b5314d4dc5ef18b`。每行是观察值。脚本正常退出只表示取到了观察值，判定以报告和验证计划为准。

```text
C1 default-controller sample= 256 proc_called= 0 admitted= True status= running reason= 
C1 scheduler-only sample= 47 proc_called= 1 admitted= False status= queued reason= pressure_emergency
C2 202 approved= False mode= local switch= allowed active= B
C2 202 approved= True mode= external switch= blocked active= A
C3 ControllerError 503 run deferred: insufficient_headroom messages_before= 0 after= 1
C4 initial= queued first_two= ['completed', 'completed'] occupies_slot= True controller= queued has_thread= False third_called= False
C5 acp_field mcp_isError= [] receipts= ['completed'] prompts= 2 cli= 1 state= completed summary= completed
C6 acp_field ledger_on_new_client= False
C5 mcp_handler mcp_isError= [False] receipts= ['accepted'] prompts= 1 cli= 0 state= completed summary= none
C6 mcp_handler ledger_on_new_client= False
C7 allowed_none_tool_count= 11
C8 cancel_response= cancelled previous_worker_alive= True second_lease_granted= True
C9 mocked_input_after_right_up= ['tap']
C10 probe_during_freehand= [('--version',), ('--help',)]
C11 image_block_keys= [['attachment_id', 'height', 'mime_type', 'sha256', 'size_bytes', 'type', 'width']]
```

- C1 替换内存读取函数，比较默认控制器与独立调度器。C2 对照待批和已批准两种状态。C3 在 100 MiB 可用量、80 MiB 需求和 64 MiB 预留下观察拒绝后的存档。
- C4 用两个可控的模拟指挥回合占满用户任务位，检查第三个提交。C8 让旧模拟工作线程延迟退出。二者只验证队列与许可时序，不能据此认定已发生真实进程树重叠。
- C5 在同一控制器流程对照测试专用 ACP 字段和真实网关工具处理函数。后者直接注入已授权的调用上下文，跳过 HTTP 传输与认证，ACP 对端和 CLI 皆模拟。C6 在同目录重建客户端，再按原运行 ID 查询。C7 只枚举工具，没有发起任何工具动作。
- C9 截获输入后端调用，未运行 adb。C10 替换查找与探测函数，只记录尝试的参数。C11 使用合成小图与声称支持图片的模拟对端，只记录图片字段名称。

## 复现材料

下方 Python 代码仅适用于所审版本。在干净导出的根目录运行，使用临时 HOME、TMPDIR 与隔离依赖，把代码另存到副本外的 `cases.py`。命令为 `PYTHONPATH=device-app:tests python3 /临时目录/cases.py`。不需要板卡、真实账号、模型服务或系统级安装。修复后应把各观察值改写成产品断言，内部接口如有改动需同步更新测试夹具。

```python
"""Read-only source review of b7885b2. All runtime state in temporary dirs. Fake ACP and CLI."""
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch
import asyncio, json, time
from test_v2_protocols_and_acp import _FakeACPTransport
from pinea_hw.v2.controller import V2Controller
from pinea_hw.v2.freehand_acp import FreeHandACPClient
from pinea_hw.v2.accounts import BindingEntry, AccountBusyError
from pinea_hw.v2.contracts import ApprovalStatus
from pinea_hw.v2.scheduler import MemoryScheduler
from pinea_hw.gateway import server

def fixture(work, sample=lambda: 400):
    c = V2Controller(data_dir=work, mem_sampler=sample)
    a = c.accounts
    a.upsert_account('A', provider='codex', activate=True, approval_status=ApprovalStatus.PASSED, logged_in=True)
    for i,role,proto in [('coord','coordinator','openai_responses'),('child','executor','cli')]:
        a.add_or_update_binding('A', BindingEntry(binding_id=i,role=role,provider='codex',protocol=proto,model='gpt-5.2-codex',api_key='dummy-for-offline-test',approval_status=ApprovalStatus.PASSED,logged_in=True,billing_mode='subscription'))
    a.set_coordinator_binding('A','coord')
    return c

with TemporaryDirectory() as w, patch("pinea_hw.v2.scheduler.read_proc_mem_available_mib", return_value=47) as proc:
    c=V2Controller(data_dir=w)
    for name,s in [('default-controller', c.scheduler),('scheduler-only', MemoryScheduler())]:
        proc.reset_mock()
        a=s.sample_now()
        adm=s.admit_user_task('r','s',demand_mib=80)
        print('C1',name,'sample=',a,'proc_called=',proc.call_count,'admitted=',adm.admitted,'status=',adm.status,'reason=',adm.reason)

for approved in [False,True]:
    with TemporaryDirectory() as w:
        c=fixture(w)
        c.accounts.upsert_account('B',provider='codex',activate=False)
        c.control.set_preferred_pc('lab')
        status,req=c.control.request_control('lab',request_id='req',target_id='aux')
        if approved: c.control.approve_control_request('req')
        try:
            c.activate_account('B')
            result='allowed'
        except AccountBusyError as exc:
            result='blocked'
        print('C2',status,'approved=',approved,'mode=',c.control.mode.value,'switch=',result,'active=',c.accounts.active_account_id())

with TemporaryDirectory() as w:
    c=fixture(w, lambda:100)
    sess=c.sessions.create_session('A')
    before=len(c.sessions.get_messages(sess.session_id)[0])
    try: c.submit_message(sess.session_id,text='offline')
    except Exception as exc:
        print('C3',type(exc).__name__,getattr(exc,'http_status',None),str(exc),'messages_before=',before,'after=',len(c.sessions.get_messages(sess.session_id)[0]))

from threading import Event
from pinea_hw.v2.freehand_acp import ACPTurnResult
with TemporaryDirectory() as w:
    c=fixture(w)
    s=c.scheduler
    pending=[Event(),Event()]
    complete=[Event(),Event()]
    turns=[]
    def pause_coordinator(**kw):
        turns.append(kw['run_id'])
        n=len(turns)-1
        if n<2:
            pending[n].set()
            assert complete[n].wait(4)
        return ACPTurnResult('fake_session_'+str(n),'simulated response')
    c.freehand.run_coordinator_turn=pause_coordinator
    started=[]
    for i in [0,1]:
        res=c.submit_message(c.sessions.create_session('A').session_id,text='offline',async_exec=True)
        started.append(res['run_id'])
        assert pending[i].wait(2)
    queued=c.submit_message(c.sessions.create_session('A').session_id,text='offline',async_exec=True)
    rid=queued['run_id']
    for i in [0,1]:
        complete[i].set()
        c._bg_threads[started[i]].join(2)
    time.sleep(0.25)
    print('C4','initial=',queued['state'],'first_two=',[c._runs[x].state.value for x in started],'occupies_slot=',rid in [slot.run_id for slot in s.running_runs()],'controller=',c._runs[rid].state.value,'has_thread=',rid in c._bg_threads,'third_called=',rid in turns)

for route in ['acp_field','mcp_handler']:
    with TemporaryDirectory() as w:
        c=fixture(w)
        calls=[]
        counts=[]
        outcomes=[]
        class MockCLI:
            def is_plan_bridge_rejected(self, cfg): return False
            def probe_all(self): return {'codex':{'ready':True}}
            def execute(self, req):
                calls.append('cli')
                return dict(ok=True,text='dummy result',cost_minor=0,elapsed_ms=1)
        def factory(cmd,env,cwd):
            def script(tr,payload):
                method=payload.get('method')
                rid=payload.get('id')
                if method=='initialize': res={'protocolVersion':1}
                elif method in ['session/new','session/load']: res={'sessionId':'fh_test'}
                elif method=='session/prompt':
                    counts.append('prompt')
                    res={'stopReason':'end_turn'}
                    if len(counts)==1:
                        args=dict(call_id='call_1',target_backend='codex',binding_id='child',task='test')
                        if route=='acp_field':
                            res={'stopReason':'tool_use','delegation':args}
                        else:
                            run_id=next(iter(c._runs))
                            reply=asyncio.run(server._handle_mcp_tool_call(SimpleNamespace(v2=c),1,server.INTERNAL_DELEGATION_TOOL,args,caller_kind='freehand',fh_info={'allowed_tools':{server.INTERNAL_DELEGATION_TOOL},'run_id':run_id}))
                            outcomes.append(json.loads(reply.body)['result']['isError'])
                    if 'delegation' not in res:
                        tr.push_incoming({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'fh_test','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'simulated response'}}}})
                else: return
                tr.push_incoming({'jsonrpc':'2.0','id':rid,'result':res})
            return _FakeACPTransport(script)
        c.cli_executors=MockCLI()
        c.freehand=FreeHandACPClient(data_dir=w,account_manager=c.accounts,approval_gate=c.approvals,scheduler=c.scheduler,transport_factory=factory)
        rec=c.submit_message(c.sessions.create_session('A').session_id,text='offline')
        hand=c.freehand.ledger.get_run(rec['run_id'])
        print('C5',route,'mcp_isError=',outcomes,'receipts=',[r.status for r in hand.receipts],'prompts=',len(counts),'cli=',len(calls),'state=',rec['state'],'summary=',rec['summary_status'])
        c.freehand.hook_bridge.stop()
        empty=FreeHandACPClient(data_dir=w,account_manager=c.accounts,approval_gate=c.approvals,scheduler=c.scheduler,transport_factory=factory)
        print('C6',route,'ledger_on_new_client=',empty.ledger.get_run(rec['run_id']) is not None)

print('C7','allowed_none_tool_count=',len(server._list_mcp_tools_for_caller(SimpleNamespace(is_legacy_core_proxy=False),caller_kind='freehand',role=None,fh_info={'allowed_tools':set()})))

with TemporaryDirectory() as w:
    c=fixture(w)
    s=c.scheduler
    began,finish=Event(),Event()
    def delayed_stop(**kw):
        assert s.acquire_heavy_slot('lease_1', run_id=kw['run_id'],kind='freehand')
        began.set()
        assert finish.wait(4)
        s.release_heavy_slot('lease_1')
        return ACPTurnResult('fake_session','stopped',cancelled=True)
    c.freehand.run_coordinator_turn=delayed_stop
    sid=c.sessions.create_session('A').session_id
    rid=c.submit_message(sid,text='offline',async_exec=True)['run_id']
    assert began.wait(2)
    cancelled=c.cancel_session(sid,run_id=rid)
    print('C8','cancel_response=',cancelled['status'],'previous_worker_alive=',c._bg_threads[rid].is_alive(),'second_lease_granted=',bool(s.acquire_heavy_slot('lease_2',run_id='r_2')))
    finish.set()
    c._bg_threads[rid].join(2)

from pinea_hw.hid.adb_hid import ADBHIDBackend
adb=ADBHIDBackend()
with patch.object(adb,'_run_input') as record:
    adb.mouse_button('right',False)
    print('C9','mocked_input_after_right_up=',[t.args[0] for t in record.call_args_list])

from pinea_hw.v2.cli_executors import CLIExecutorManager
with TemporaryDirectory() as w:
    c=fixture(w)
    s=c.scheduler
    assert s.acquire_heavy_slot('owner',run_id='task',kind='freehand')
    mgr=CLIExecutorManager(s,c.approvals,c.events,c.accounts,c.sessions)
    with patch.object(mgr,'_which',return_value='/mock/codex'), patch.object(mgr,'_check_auth_ready',return_value=True), patch.object(mgr,'_run_probe_cmd',return_value=(0,'codex 0.1.0','')) as probes:
        mgr.probe_cli('codex')
        print('C10','probe_during_freehand=',[t.args[1] for t in probes.call_args_list])

from io import BytesIO
from PIL import Image
with TemporaryDirectory() as w:
    c=fixture(w)
    data=BytesIO()
    Image.new('RGB',(5,5),(100,150,200)).save(data,format='PNG')
    received=[]
    def factory2(cmd,env,cwd):
        def script(tr,payload):
            method=payload.get('method')
            if method=='initialize': res={'protocolVersion':1,'agentCapabilities':{'promptCapabilities':{'image':True}}}
            elif method=='session/new': res={'sessionId':'fh_test'}
            elif method=='session/prompt':
                received.extend(payload['params']['prompt'])
                res={'stopReason':'end_turn','text':'simulated'}
            else: return
            tr.push_incoming({'jsonrpc':'2.0','id':payload.get('id'),'result':res})
        return _FakeACPTransport(script)
    c.freehand=FreeHandACPClient(data_dir=w,account_manager=c.accounts,approval_gate=c.approvals,scheduler=c.scheduler,transport_factory=factory2)
    rec=c.submit_message(c.sessions.create_session('A').session_id,text='image prompt',images=[data.getvalue()])
    print('C11','image_block_keys=',[sorted(b.keys()) for b in received if b.get('type')=='image'])
    c.freehand.hook_bridge.stop()
```
