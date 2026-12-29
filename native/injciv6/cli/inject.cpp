//
// CivLinkInject.exe - inject / unload the CivLink hook DLL (injciv6 v0.4.1 ABI).
//
//   CivLinkInject.exe inject <pid|exe-name> [dll-path]
//   CivLinkInject.exe remove <pid|exe-name> [dll-path]
//   CivLinkInject.exe status <pid|exe-name> [dll-path]
//
// Exit code 0 = success, 2 = operation failed, 1 = usage / resolution error.
// Output is a single machine readable line; the desktop app never parses dialogs.
//
#include "inject.h"
#include "platform.h"

#include <stdio.h>
#include <stdlib.h>
#include <wchar.h>
#include <windows.h>
#include <shellapi.h>

#ifdef _CPU_X64
#define DEFAULT_DLL L"hookdll64.dll"
#endif
#ifdef _CPU_X86
#define DEFAULT_DLL L"hookdll32.dll"
#endif

static void usage(void) {
    printf("usage: CivLinkInject.exe <inject|remove|status> <pid|exe-name> [dll-path]\n");
}

static bool resolve_pid(const wchar_t *arg, DWORD *out) {
    if (!arg || !*arg) return false;
    wchar_t *end = NULL;
    unsigned long v = wcstoul(arg, &end, 10);
    if (end && *end == L'\0' && v > 0 && v <= 0xFFFFFFF0UL) {
        *out = (DWORD)v;
        return true;
    }
    DWORD pid = find_pid_by_name(arg);
    if (pid == 0) return false;
    *out = pid;
    return true;
}

static bool default_dll(wchar_t *buf, DWORD cap) {
    DWORD n = GetModuleFileNameW(NULL, buf, cap);
    if (n == 0 || n >= cap) return false;
    wchar_t *pos = wcsrchr(buf, L'\\');
    if (!pos) return false;
    pos[1] = L'\0';
    size_t used = wcslen(buf);
    if (used + wcslen(DEFAULT_DLL) + 1 > cap) return false;
    wcscpy(buf + used, DEFAULT_DLL);
    return true;
}

static bool file_exists(const wchar_t *path) {
    DWORD a = GetFileAttributesW(path);
    return a != INVALID_FILE_ATTRIBUTES && !(a & FILE_ATTRIBUTE_DIRECTORY);
}

static int run(int argc, wchar_t **argv) {
    if (argc < 3) {
        usage();
        return 1;
    }
    const wchar_t *cmd = argv[1];
    DWORD pid = 0;
    if (!resolve_pid(argv[2], &pid)) {
        printf("FAIL target-not-found arg=%ls\n", argv[2]);
        return 1;
    }
    wchar_t dll[MAX_PATH * 2];
    if (argc >= 4 && argv[3][0]) {
        if (wcslen(argv[3]) >= MAX_PATH * 2) {
            printf("FAIL dll-path-too-long\n");
            return 1;
        }
        wcscpy(dll, argv[3]);
    } else if (!default_dll(dll, MAX_PATH * 2)) {
        printf("FAIL dll-path-unavailable\n");
        return 1;
    }
    grant_se_debug_privilege();

    if (wcscmp(cmd, L"status") == 0) {
        HMODULE h = find_module_handle_from_pid(pid, wcsrchr(dll, L'\\') ? wcsrchr(dll, L'\\') + 1 : dll);
        printf("%s pid=%lu\n", h ? "LOADED" : "NOTLOADED", (unsigned long)pid);
        return 0;
    }
    if (wcscmp(cmd, L"inject") == 0) {
        if (!file_exists(dll)) {
            printf("FAIL dll-missing pid=%lu\n", (unsigned long)pid);
            return 2;
        }
        const wchar_t *leaf = wcsrchr(dll, L'\\') ? wcsrchr(dll, L'\\') + 1 : dll;
        if (find_module_handle_from_pid(pid, leaf)) {
            printf("ALREADY LOADED pid=%lu runtime-version-unverified\n", (unsigned long)pid);
            return 0;
        }
        if (inject_dll(pid, dll)) {
            printf("INJECT OK pid=%lu\n", (unsigned long)pid);
            return 0;
        }
        printf("INJECT FAIL pid=%lu error=%lu\n", (unsigned long)pid, (unsigned long)GetLastError());
        return 2;
    }
    if (wcscmp(cmd, L"remove") == 0) {
        const wchar_t *leaf = wcsrchr(dll, L'\\') ? wcsrchr(dll, L'\\') + 1 : dll;
        HMODULE h = find_module_handle_from_pid(pid, leaf);
        if (!h) {
            printf("REMOVE OK pid=%lu already=1\n", (unsigned long)pid);
            return 0;
        }
        if (remove_module(pid, h)) {
            printf("REMOVE OK pid=%lu\n", (unsigned long)pid);
            return 0;
        }
        printf("REMOVE FAIL pid=%lu\n", (unsigned long)pid);
        return 2;
    }
    usage();
    return 1;
}

int main(void) {
    int argc = 0;
    LPWSTR *argv = CommandLineToArgvW(GetCommandLineW(), &argc);
    if (!argv) return 1;
    int rc = run(argc, argv);
    LocalFree(argv);
    return rc;
}
