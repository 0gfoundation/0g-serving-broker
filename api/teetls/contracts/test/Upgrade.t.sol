// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;

import {Initializable} from "@openzeppelin/contracts/proxy/utils/Initializable.sol";
import {ERC1967Utils} from "@openzeppelin/contracts/proxy/ERC1967/ERC1967Utils.sol";
import {Ownable} from "@openzeppelin/contracts/access/Ownable.sol";
import {ProxyAdmin} from "@openzeppelin/contracts/proxy/transparent/ProxyAdmin.sol";
import {
    ITransparentUpgradeableProxy,
    TransparentUpgradeableProxy
} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {TeeTLSVendorRegistry as Registry} from "../src/TeeTLSVendorRegistry.sol";

interface VmUpgrade {
    function load(address target, bytes32 slot) external view returns (bytes32);
    function expectRevert(bytes4 selector) external;
    function expectRevert(bytes calldata reason) external;
    function prank(address sender) external;
}

// Test-only implementation. The appended field must not overlap the v1 mapping.
contract RegistryV2 is Registry {
    uint256 public revision;

    function setRevision(uint256 value) external onlyPublisher {
        revision = value;
    }
}

contract UpgradeTest {
    VmUpgrade private constant vm = VmUpgrade(address(uint160(uint256(keccak256("hevm cheat code")))));
    address private constant publisher = address(11);
    address private constant guardian = address(12);
    address private constant nominee = address(13);
    address private constant newGuardian = address(14);
    string private constant origin = "https://api.example/long-path/compatible-mode/v1";
    Registry private registry;
    Registry private implementation;
    ProxyAdmin private admin;
    ITransparentUpgradeableProxy private proxy;

    function setUp() public {
        implementation = new Registry();
        address target = address(
            new TransparentUpgradeableProxy(
                address(implementation), address(this), abi.encodeCall(Registry.initialize, (publisher, guardian))
            )
        );
        registry = Registry(target);
        proxy = ITransparentUpgradeableProxy(target);
        admin = ProxyAdmin(address(uint160(uint256(vm.load(target, ERC1967Utils.ADMIN_SLOT)))));
        require(admin.owner() == address(this));
    }

    function testInitializerLocked() public {
        vm.expectRevert(Initializable.InvalidInitialization.selector);
        implementation.initialize(nominee, newGuardian);
        vm.expectRevert(Initializable.InvalidInitialization.selector);
        registry.initialize(nominee, newGuardian);
        require(registry.publisher() == publisher && registry.guardian() == guardian);
    }

    function testOnlyAdminOwnerCanUpgrade() public {
        RegistryV2 next = new RegistryV2();
        address[3] memory denied = [publisher, guardian, nominee];
        for (uint256 i; i < denied.length; ++i) {
            vm.expectRevert(abi.encodeWithSelector(Ownable.OwnableUnauthorizedAccount.selector, denied[i]));
            vm.prank(denied[i]);
            admin.upgradeAndCall(proxy, address(next), "");
        }
        // The admin owner itself cannot bypass ProxyAdmin via the proxy.
        (bool ok,) = address(proxy).call(abi.encodeCall(proxy.upgradeToAndCall, (address(next), bytes(""))));
        require(!ok && currentImplementation() == address(implementation));
    }

    function currentImplementation() private view returns (address) {
        return address(uint160(uint256(vm.load(address(proxy), ERC1967Utils.IMPLEMENTATION_SLOT))));
    }

    function testRevertedUpgradeIsAtomic() public {
        vm.prank(publisher);
        registry.addVendor("a", origin);
        RegistryV2 next = new RegistryV2();
        vm.expectRevert(Initializable.InvalidInitialization.selector);
        admin.upgradeAndCall(proxy, address(next), abi.encodeCall(Registry.initialize, (nominee, newGuardian)));
        vm.expectRevert(abi.encodeWithSelector(ERC1967Utils.ERC1967InvalidImplementation.selector, nominee));
        admin.upgradeAndCall(proxy, nominee, "");
        require(currentImplementation() == address(implementation));
        require(registry.publisher() == publisher && registry.guardian() == guardian && registry.isAllowed("a", origin));
    }

    function testFuzzUpgradePreservesStateAndPermissions(uint256 revision) public {
        vm.prank(publisher);
        registry.addVendor("a", origin);
        vm.prank(publisher);
        registry.addVendor("a", "https://b.test");
        vm.prank(guardian);
        registry.disableVendor("a", "https://b.test");
        vm.prank(publisher);
        registry.proposePublisher(nominee);
        vm.prank(publisher);
        registry.proposeGuardian(newGuardian);
        bytes32 beforeData = keccak256(abi.encode(registry.getAllVendors()));
        RegistryV2 next = new RegistryV2();
        admin.upgradeAndCall(proxy, address(next), "");
        require(currentImplementation() == address(next) && admin.owner() == address(this));
        vm.expectRevert(Initializable.InvalidInitialization.selector);
        registry.initialize(nominee, newGuardian);
        RegistryV2 upgraded = RegistryV2(address(proxy));
        require(upgraded.revision() == 0);
        vm.prank(publisher);
        upgraded.setRevision(revision);
        require(upgraded.revision() == revision && keccak256(abi.encode(registry.getAllVendors())) == beforeData);
        require(registry.publisher() == publisher && registry.guardian() == guardian);
        require(registry.pendingPublisher() == nominee && registry.pendingGuardian() == newGuardian);
        require(registry.isAllowed("a", origin) && !registry.isAllowed("a", "https://b.test"));
        vm.expectRevert(Registry.Unauthorized.selector);
        vm.prank(guardian);
        registry.enableVendor("a", "https://b.test");
        vm.prank(guardian);
        registry.disableVendor("a", origin);
        vm.prank(newGuardian);
        registry.acceptGuardian();
        vm.prank(nominee);
        registry.acceptPublisher();
        vm.expectRevert(Registry.Unauthorized.selector);
        vm.prank(publisher);
        registry.enableVendor("a", origin);
        vm.prank(nominee);
        registry.enableVendor("a", origin);
        vm.prank(nominee);
        registry.addVendor("b", origin);
        vm.prank(newGuardian);
        registry.disableVendor("b", origin);
        require(registry.getAllVendors().length == 3 && registry.getEnabledVendors().length == 1);
        require(registry.isAllowed("a", origin) && !registry.isAllowed("b", origin) && upgraded.revision() == revision);
    }
}
