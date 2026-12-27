# -*- coding: utf-8 -*-
"""验收：不传 -token 时，下载口令每次启动都必须重新随机生成。

背景：以前 start.bat 把口令写死成固定的一串，下载页地址因此可以收藏 ——
方便是方便，但拿到过一次地址的人以后永远能下载。现在改成每次随机，
这个脚本就是防它哪天被改回去的回归断言。

另外顺带断言：随机源读不到时不能静默降级成 "letmein"（那是把权限直接送人），
现在的实现是 log.Fatalf 直接退出。

用法：python _verify/check_token_random.py [exe路径]
"""
import os
import subprocess
import sys
import time

D = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
EXE = os.path.abspath(sys.argv[1]) if len(sys.argv) > 1 else os.path.join(D, 'medreview.exe')
RUN = os.path.join(D, '_verify', 'tokchk')

results = []


def check(name, ok, detail=''):
    results.append((name, bool(ok), detail))
    print('  [%s] %s%s' % ('PASS' if ok else 'FAIL', name, ('  -- ' + detail) if detail else ''))
    sys.stdout.flush()


def fresh_dir(path):
    """只改名让路，不真删（本机安全机制会拦整轮累计删除）。"""
    if os.path.exists(path):
        try:
            os.replace(path, '%s_trash_%s' % (path, time.strftime('%H%M%S')))
        except OSError:
            pass
    os.makedirs(path, exist_ok=True)


def token_of(port, tag):
    """起一个隔离实例，返回 (下载口令, 控制台日志)。"""
    cwd = os.path.join(RUN, tag)
    os.makedirs(cwd, exist_ok=True)
    logp = os.path.join(cwd, 'out.log')
    lf = open(logp, 'wb')
    p = subprocess.Popen(
        [EXE, '-addr', '127.0.0.1:%d' % port,
         '-allow-query-token',  # download URL carries ?t=<token> only in query-token mode (opt-in)
         '-db', os.path.join(cwd, 't.db'), '-cache', os.path.join(cwd, 'cache')],
        cwd=cwd, stdout=lf, stderr=subprocess.STDOUT,
        creationflags=getattr(subprocess, 'CREATE_NO_WINDOW', 0))
    try:
        # urls.txt 是端口占住之后才写的，能读到就说明这次真的起来了
        uf = os.path.join(cwd, 'urls.txt')
        txt = ''
        for _ in range(60):
            if os.path.exists(uf):
                try:
                    txt = open(uf, encoding='utf-8').read()
                except OSError:
                    txt = ''
                if txt.strip():
                    break
            time.sleep(0.5)
        return txt, p
    finally:
        pass


def main():
    print('exe =', EXE)
    if not os.path.exists(EXE):
        print('找不到 exe:', EXE)
        return 2
    fresh_dir(RUN)

    procs = []
    try:
        print()
        print('=== A. 两次启动的口令必须不同 ===')
        t1, p1 = token_of(8141, 'a')
        procs.append(p1)
        t1_line = [l for l in t1.splitlines() if 'download.html' in l]
        tok1 = t1_line[0].split('?t=')[1].strip() if t1_line and '?t=' in t1_line[0] else ''
        check('第一次启动写出了下载页地址', bool(t1_line), repr(t1_line[:1]))
        check('第一次的口令是 24 位 hex', len(tok1) == 24 and all(c in '0123456789abcdef' for c in tok1), tok1)

        p1.terminate()
        try:
            p1.wait(timeout=15)
        except Exception:
            p1.kill()
        time.sleep(1)

        t2, p2 = token_of(8142, 'b')
        procs.append(p2)
        t2_line = [l for l in t2.splitlines() if 'download.html' in l]
        tok2 = t2_line[0].split('?t=')[1].strip() if t2_line and '?t=' in t2_line[0] else ''
        check('第二次启动写出了下载页地址', bool(t2_line), repr(t2_line[:1]))
        check('两次口令不一样（每次启动都换）', tok1 != tok2 and len(tok2) == 24,
              '%s vs %s' % (tok1, tok2))

        print()
        print('=== B. 显式指定 -token 时按指定的来（想固定还是可以的）===')
        cwd = os.path.join(RUN, 'c')
        os.makedirs(cwd, exist_ok=True)
        lf = open(os.path.join(cwd, 'out.log'), 'wb')
        p3 = subprocess.Popen(
            [EXE, '-addr', '127.0.0.1:8143', '-token', 'myfixedpw',
             '-allow-query-token',  # download URL carries ?t=<token> only in query-token mode (opt-in)
             '-db', os.path.join(cwd, 't.db'), '-cache', os.path.join(cwd, 'cache')],
            cwd=cwd, stdout=lf, stderr=subprocess.STDOUT,
            creationflags=getattr(subprocess, 'CREATE_NO_WINDOW', 0))
        procs.append(p3)
        uf = os.path.join(cwd, 'urls.txt')
        txt = ''
        for _ in range(60):
            if os.path.exists(uf):
                try:
                    txt = open(uf, encoding='utf-8').read()
                except OSError:
                    txt = ''
                if txt.strip():
                    break
            time.sleep(0.5)
        line = [l for l in txt.splitlines() if 'download.html' in l]
        check('显式 -token 时地址里就是那个口令',
              bool(line) and line[0].endswith('?t=myfixedpw'), repr(line[:1]))

        print()
        print('=== C. 源码断言（防改回去）===')
        main_go = open(os.path.join(D, 'main.go'), encoding='utf-8').read()
        # 注释里会提到 letmein 这个历史坑，断言要看的是代码里不再 return 它
        check('随机源失败时不再静默返回 letmein', 'return "letmein"' not in main_go)
        # 现在是 fatalf（无黑窗版会把日志弹出来再退），不是裸的 log.Fatalf
        check('生成失败会 fatalf 退出', 'fatalf("无法生成随机下载口令' in main_go)
        check('口令是 12 字节熵（24 个 hex 字符）', 'make([]byte, 12)' in main_go)
        bat = os.path.join(D, 'start.bat')
        # 2026-09-25：start.bat 恢复使用且支持用户输入口令 ——
        # 禁止的是「写死具体口令」：这里只比对前缀，避免把历史口令原文写进公开仓库。
        # ⚠️ 这一行必须定义在 if 之外：下面 README 那条断言（不管 bat 在不在）都要用它，
        # 缩进成 0 还会打断外层的 if / try 块，直接把整个脚本变成语法错误。
        OLD_FIXED_TOKEN_PREFIX = 'b8cd6dd26'
        if os.path.exists(bat):
            bat_txt = open(bat, encoding='gbk', errors='replace').read()
            # 只看真正会被执行的行：rem 注释里提到 -token 不算
            # （比如记录"参数被拼乱"这类历史 bug 的注释就会写到 -token）
            tok_lines = [l for l in bat_txt.splitlines()
                         if '-token' in l and not l.lstrip().lower().startswith('rem')]
            ok = all(('!TOKEN!' in l or '-token <你的口令>' in l) for l in tok_lines) and OLD_FIXED_TOKEN_PREFIX not in bat_txt
            check('start.bat 不写死口令（只用 !TOKEN! 变量）', ok,
                  str(tok_lines))
            # P0：回车（默认=是）与拖拽启动时 GPUQC 都必须有值，否则空 -gpuqc
            # 是 string flag，会吞掉后面拼的 -token/-addr。放在文件顶部初始化
            # 才能覆盖「拖文件夹直接 goto :check」那条路径。
            check('start.bat 初始化 GPUQC=y（回车/拖拽路径都非空）',
                  'set "GPUQC=y"' in bat_txt, '')
        else:
            check('start.bat 已移除（不再用 bat 启动）', True)
        rd = open(os.path.join(D, 'README.md'), encoding='utf-8').read()
        check('README 里不再出现那串固定口令', OLD_FIXED_TOKEN_PREFIX not in rd)

        print()
        print('=== D. 真实启动：口令与端口必须生效（P0 回归）===')
        # 传统 grep 只验证文本里有 -token，抓不到「空 -gpuqc 吞掉后面的
        # -token/-addr」这类拼接 bug。这里按 start.bat 的参数顺序真实起一次
        # 服务，用 HTTP 请求证明固定口令和随机端口都真的生效了。
        # 设 MEDREVIEW_SKIP_RUNTIME_CHECK=1 可显式跳过（例如只做静态检查时）。
        if os.environ.get('MEDREVIEW_SKIP_RUNTIME_CHECK') == '1':
            check('真实启动回归（环境变量明确跳过）', True, 'MEDREVIEW_SKIP_RUNTIME_CHECK=1')
        else:
            import socket
            import urllib.error
            import urllib.request

            s = socket.socket()
            s.bind(('127.0.0.1', 0))
            port = s.getsockname()[1]
            s.close()
            fixed_token = 'rtcheck-fixed-token'
            cwd = os.path.join(RUN, 'runtime')
            media = os.path.join(cwd, 'media')
            os.makedirs(media, exist_ok=True)
            lf = open(os.path.join(cwd, 'out.log'), 'wb')
            # 参数顺序对齐 start.bat:92：-gpuqc 在 -token/-addr 之前。
            # P0 修复前回车时 GPUQC 未定义，空 -gpuqc 会吞掉 -token/-addr：
            # 届时端口上根本起不来（或口令变成随机的），下面三条断言都会失败。
            p4 = subprocess.Popen(
                [EXE, '-vres', '720', '-ires', '1600', '-gpuqc', 'y',
                 '-root', media, '-token', fixed_token,
                 '-addr', '127.0.0.1:%d' % port,
                 '-db', os.path.join(cwd, 't.db'),
                 '-cache', os.path.join(cwd, 'cache')],
                cwd=cwd, stdout=lf, stderr=subprocess.STDOUT,
                creationflags=getattr(subprocess, 'CREATE_NO_WINDOW', 0))
            procs.append(p4)  # 统一由外层 finally 清理
            base = 'http://127.0.0.1:%d' % port
            ready = False
            for _ in range(80):
                if p4.poll() is not None:
                    break
                try:
                    with urllib.request.urlopen(base + '/api/status', timeout=1) as r:
                        ready = (r.status == 200)
                        if ready:
                            break
                except Exception:
                    time.sleep(0.25)
            check('随机端口上 /api/status 真实就绪', ready,
                  '%s rc=%s' % (base, p4.poll()))

            def status(path, cookie=None):
                req = urllib.request.Request(base + path)
                if cookie:
                    req.add_header('Cookie', cookie)
                try:
                    with urllib.request.urlopen(req, timeout=5) as r:
                        return r.status
                except urllib.error.HTTPError as e:
                    return e.code
                except Exception:
                    return -1

            if ready:
                # /api/export 需要 folder 参数（zip.go:237 缺参会 400）；
                # 带 folder=1 才能区分「鉴权通过」与「缺参数」，避免把 400 误判为失败。
                no_auth = status('/api/export?folder=1')
                with_auth = status('/api/export?folder=1', 'mr_dl=' + fixed_token)
                check('不带口令时 /api/export 被拒', no_auth in (401, 403),
                      'HTTP %d' % no_auth)
                check('固定 -token 在端口上真实生效', with_auth == 200,
                      'HTTP %d' % with_auth)
                check('端口是本次随机值（未被空 -gpuqc 吞掉）', port != 8080,
                      str(port))
            else:
                check('不带口令时 /api/export 被拒', False, '服务未就绪，无法验证')
                check('固定 -token 在端口上真实生效', False, '服务未就绪，无法验证')
    finally:
        for p in procs:
            if p.poll() is None:
                p.terminate()
                try:
                    p.wait(timeout=10)
                except Exception:
                    p.kill()

    print()
    print('=' * 60)
    failed = [r for r in results if not r[1]]
    print('共 %d 项，通过 %d，失败 %d' % (len(results), len(results) - len(failed), len(failed)))
    print('=' * 60)
    for n, _, d in failed:
        print('  FAIL: %s  %s' % (n, d))
    return 1 if failed else 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception:
        import traceback
        traceback.print_exc()
        sys.exit(2)
