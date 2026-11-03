use std::fs::File;
use std::io;
use std::os::fd::AsRawFd;
use std::path::Path;

use super::{read_config_bytes, Activation, VirtioDevice};

const DEVICE_ID: u32 = 27;
const QUEUE_SIZES: [u16; 1] = [16];
pub const PMEM_ALIGN: u64 = 16 << 20;

pub struct PmemImage {
    host: *mut u8,
    len: u64,
    file_len: u64,
}

unsafe impl Send for PmemImage {}
unsafe impl Sync for PmemImage {}

impl PmemImage {
    pub fn map(path: &Path) -> io::Result<Self> {
        let file = File::open(path)?;
        let file_len = file.metadata()?.len();
        if file_len == 0 {
            return Err(io::Error::other("an empty image"));
        }
        let len = file_len.next_multiple_of(PMEM_ALIGN);
        unsafe {
            let base = libc::mmap(
                std::ptr::null_mut(),
                len as usize,
                libc::PROT_READ,
                libc::MAP_PRIVATE | libc::MAP_ANON,
                -1,
                0,
            );
            if base == libc::MAP_FAILED {
                return Err(io::Error::last_os_error());
            }
            let image = libc::mmap(
                base,
                file_len.next_multiple_of(crate::layout::HOST_PAGE) as usize,
                libc::PROT_READ,
                libc::MAP_PRIVATE | libc::MAP_FIXED,
                file.as_raw_fd(),
                0,
            );
            if image == libc::MAP_FAILED {
                let e = io::Error::last_os_error();
                libc::munmap(base, len as usize);
                return Err(e);
            }
            Ok(Self {
                host: base.cast(),
                len,
                file_len,
            })
        }
    }

    pub fn host(&self) -> *mut u8 {
        self.host
    }

    pub fn len(&self) -> u64 {
        self.len
    }

    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    pub fn file_len(&self) -> u64 {
        self.file_len
    }
}

impl Drop for PmemImage {
    fn drop(&mut self) {
        unsafe { libc::munmap(self.host.cast(), self.len as usize) };
    }
}

pub struct Pmem {
    start: u64,
    size: u64,
    active: Option<Activation>,
}

impl Pmem {
    pub fn new(start: u64, size: u64) -> Self {
        Self {
            start,
            size,
            active: None,
        }
    }

    fn config(&self) -> [u8; 16] {
        let mut c = [0u8; 16];
        c[..8].copy_from_slice(&self.start.to_le_bytes());
        c[8..].copy_from_slice(&self.size.to_le_bytes());
        c
    }
}

impl VirtioDevice for Pmem {
    fn device_id(&self) -> u32 {
        DEVICE_ID
    }

    fn features(&self) -> u64 {
        0
    }

    fn queue_max_sizes(&self) -> &[u16] {
        &QUEUE_SIZES
    }

    fn read_config(&self, offset: u64, data: &mut [u8]) {
        read_config_bytes(&self.config(), offset, data);
    }

    fn activate(&mut self, activation: Activation) {
        self.active = Some(activation);
    }

    fn notify(&mut self, _queue: u32) {
        let Some(a) = self.active.as_mut() else {
            return;
        };
        let mem = &a.mem;
        let result = a.queues[0].drain(mem, |chain| match chain.writable.first() {
            Some(b) if b.len >= 4 && mem.write(b.addr, &0u32.to_le_bytes()).is_ok() => 4,
            _ => 0,
        });
        match result {
            Ok(true) => a.irq.signal_used(),
            Ok(false) => {}
            Err(e) => a.irq.fail("virtio-pmem", &e),
        }
    }

    fn reset(&mut self) {
        self.active = None;
    }
}

#[cfg(test)]
mod tests {
    use super::super::queue::testing::{memory, Driver};
    use super::super::testing::{interrupt, INTID};
    use super::*;
    use std::sync::Arc;

    const BASE: u64 = 0x4000_0000;

    #[test]
    fn the_region_is_in_the_configuration() {
        let dev = Pmem::new(192 << 30, 212 << 20);
        let mut c = [0u8; 16];
        dev.read_config(0, &mut c);
        assert_eq!(u64::from_le_bytes(c[..8].try_into().unwrap()), 192 << 30);
        assert_eq!(u64::from_le_bytes(c[8..].try_into().unwrap()), 212 << 20);
        let mut past = [0xffu8; 4];
        dev.read_config(16, &mut past);
        assert_eq!(past, [0; 4]);
    }

    #[test]
    fn a_flush_succeeds_at_once() {
        let mem = Arc::new(memory());
        let (mut drv, q) = Driver::new(&mem, BASE, 8);
        let (chip, irq) = interrupt();
        let mut dev = Pmem::new(192 << 30, 2 << 20);
        dev.activate(Activation {
            mem: mem.clone(),
            irq,
            queues: vec![q],
            features: 0,
        });
        mem.write(BASE + 0x8000, &0u32.to_le_bytes()).unwrap();
        mem.write(BASE + 0x9000, &[0xff; 4]).unwrap();
        let head = drv.add(&mem, &[(BASE + 0x8000, 4, false), (BASE + 0x9000, 4, true)]);
        dev.notify(0);
        assert_eq!(drv.take_used(&mem), Some((head, 4)));
        assert!(chip.level(INTID));
        let mut ret = [0xffu8; 4];
        mem.read(BASE + 0x9000, &mut ret).unwrap();
        assert_eq!(ret, [0; 4]);
    }

    #[test]
    fn an_image_is_mapped_whole_and_padded_to_the_alignment() {
        let dir = std::env::temp_dir().join(format!("fevvm-pmem-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("system.img");
        let data: Vec<u8> = (0..(3 << 20) + 4096).map(|i| (i % 251) as u8).collect();
        std::fs::write(&path, &data).unwrap();
        let image = PmemImage::map(&path).unwrap();
        assert_eq!(image.file_len(), data.len() as u64);
        assert_eq!(image.len(), 16 << 20);
        let seen = unsafe { std::slice::from_raw_parts(image.host(), image.len() as usize) };
        assert_eq!(&seen[..data.len()], &data[..]);
        assert!(seen[data.len()..].iter().all(|b| *b == 0));
        std::fs::remove_dir_all(&dir).unwrap();
        assert!(PmemImage::map(&dir.join("gone")).is_err());
    }
}
