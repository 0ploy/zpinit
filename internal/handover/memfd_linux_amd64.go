package handover

// sysMemfdCreate is memfd_create(2). The frozen syscall package has no
// constant for it on amd64.
const sysMemfdCreate = 319
